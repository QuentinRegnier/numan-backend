package worker

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/anti_ban_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const (
	signupRiskStreamReadBatch = 32
	signupRiskStreamBlockTime = 2 * time.Second
	signupRiskSweepInterval   = 10 * time.Second
	signupRiskSweepBatchLimit = 50
	signupRiskSweepLeaseMs    = 30_000
	signupRiskBaseBackoffMs   = 5_000
	signupRiskMaxBackoffMs    = 5 * 60_000
)

// startSignupRiskWorker lance le consommateur durable d'évaluation anti-ban-evasion à l'inscription (NL-6) :
//   - Voie rapide : Redis Stream `stream:signup_risk_eval` (réveil sub-seconde pendant le paywall).
//   - Voie de reprise durable : Sweeper PostgreSQL toutes les 10s (FOR UPDATE SKIP LOCKED sur
//     auth.signup_risk_evaluations) garantissant zéro perte même après crash ou perte du Stream Redis.
func startSignupRiskWorker(ctx context.Context) {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "worker"
	}
	consumerName := fmt.Sprintf("%s-%d", hostname, os.Getpid())

	if errGroup := redis.EnsureSignupRiskStreamGroup(ctx); errGroup != nil {
		numan_log.Warn(ctx).Err(errGroup).Dep(numan_log.DepRedis).Worker("signup_risk_worker").Msg("signup_risk_stream_group_init_failed")
	}

	// Goroutine 1 : Consommateur temps réel Redis Stream
	go func() {
		numan_log.Info(ctx).Worker("signup_risk_worker").Str("consumer", consumerName).Msg("signup_risk_stream_consumer_started")
		for {
			if ctx.Err() != nil {
				return
			}
			msgs, err := redis.XReadGroupSignupRiskEval(ctx, consumerName, signupRiskStreamReadBatch, signupRiskStreamBlockTime)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Worker("signup_risk_worker").Msg("signup_risk_stream_read_failed")
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
				}
				continue
			}
			if len(msgs) == 0 {
				continue
			}

			ackIDs := make([]string, 0, len(msgs))
			for _, msg := range msgs {
				row, found, errLoad := postgres.FuncLoadSignupRiskEvalByUserID(ctx, msg.UserID)
				if errLoad != nil {
					numan_log.Warn(ctx).Err(errLoad).Dep(numan_log.DepPostgres).Worker("signup_risk_worker").TargetUserID(msg.UserID).Msg("signup_risk_load_failed_will_retry_via_sweeper")
					continue
				}
				if !found {
					ackIDs = append(ackIDs, msg.StreamID)
					continue
				}
				if errProc := ProcessSignupRiskEvaluation(ctx, row); errProc == nil {
					ackIDs = append(ackIDs, msg.StreamID)
				}
			}
			if len(ackIDs) > 0 {
				if errAck := redis.XAckSignupRiskEval(ctx, ackIDs...); errAck != nil {
					numan_log.Warn(ctx).Err(errAck).Dep(numan_log.DepRedis).Worker("signup_risk_worker").Count(len(ackIDs)).Msg("signup_risk_stream_xack_failed")
				}
			}
		}
	}()

	// Goroutine 2 : Sweeper PostgreSQL autoritaire (reprise après crash / redémarrage / perte de Stream)
	go func() {
		numan_log.Info(ctx).Worker("signup_risk_worker").Msg("signup_risk_pg_sweeper_started")
		ticker := time.NewTicker(signupRiskSweepInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if pgInfra.WriteDB() == nil {
					continue
				}
				SweepPendingSignupRiskEvaluations(ctx, signupRiskSweepBatchLimit)
			}
		}
	}()
}

// SweepPendingSignupRiskEvaluations réclame et traite un lot d'évaluations pending/failed
// depuis PostgreSQL (utilisé par le sweeper périodique et les tests de reprise après crash).
func SweepPendingSignupRiskEvaluations(ctx context.Context, limit int) int {
	rows, err := postgres.FuncClaimPendingSignupRiskBatch(ctx, domain.NowMillis(), limit, signupRiskSweepLeaseMs)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepPostgres).Worker("signup_risk_worker").Msg("signup_risk_pg_sweep_claim_failed")
		return 0
	}
	processed := 0
	for _, row := range rows {
		if errProc := ProcessSignupRiskEvaluation(ctx, row); errProc == nil {
			processed++
		}
	}
	return processed
}

// computeSignupRiskBackoffMs calcule un backoff exponentiel borné (5s, 10s, 20s, 40s, ..., max 5m).
func computeSignupRiskBackoffMs(attempt int) int64 {
	if attempt <= 1 {
		return signupRiskBaseBackoffMs
	}
	shift := attempt - 1
	if shift > 10 {
		shift = 10
	}
	delay := int64(signupRiskBaseBackoffMs) << uint(shift)
	if delay > signupRiskMaxBackoffMs {
		delay = signupRiskMaxBackoffMs
	}
	return delay
}

// ProcessSignupRiskEvaluation exécute l'évaluation anti-ban-evasion d'un utilisateur de manière
// strictement idempotente et distingue sans ambiguïté :
//   - Erreur technique (Redis indisponible / timeout) -> status = failed (3), retry backoff exponentiel.
//   - Risque >= seuil -> status = rejected (2), quarantaine silencieuse + alerte modération, AUCUN retry infini.
//   - Risque < seuil  -> status = approved (1), autorise le paywall (checkout + webhook).
func ProcessSignupRiskEvaluation(ctx context.Context, row postgres.SignupRiskEvalRow) error {
	// Idempotence absolue : une décision terminale (approved / rejected) n'est jamais réévaluée.
	if row.Status == variables.SignupRiskStatusApproved || row.Status == variables.SignupRiskStatusRejected {
		_ = cache_service.SetSignupRiskStatusL1(ctx, row.UserID, row.Status)
		return nil
	}

	nowMs := domain.NowMillis()
	assessment, errEval := anti_ban_service.EvaluateSignupRiskStrict(
		ctx,
		row.UserID,
		row.EvalContext.IP,
		row.EvalContext.UserAgentHash,
		row.EvalContext.Platform,
		row.EvalContext.HardwareIDHash,
		row.EvalContext.DeviceInfo,
		row.EvalContext.AttVerified,
	)

	if errEval != nil {
		nextAttempts := row.Attempts + 1
		nextRetryAt := nowMs + computeSignupRiskBackoffMs(nextAttempts)
		_, errFin := postgres.FuncFinalizeSignupRiskDecision(
			ctx,
			row.UserID,
			variables.SignupRiskStatusFailed,
			assessment.RiskScore,
			assessment.Signals,
			assessment.SubnetPrefix,
			nextAttempts,
			nextRetryAt,
			errEval.Error(),
			nowMs,
		)
		if errFin != nil {
			numan_log.Error(ctx).Err(errFin).Dep(numan_log.DepPostgres).Worker("signup_risk_worker").TargetUserID(row.UserID).Msg("signup_risk_finalize_failed_state_error")
			return errFin
		}
		_ = cache_service.SetSignupRiskStatusL1(ctx, row.UserID, variables.SignupRiskStatusFailed)
		numan_log.Warn(ctx).
			Err(errEval).
			Worker("signup_risk_worker").
			TargetUserID(row.UserID).
			Int("attempts", nextAttempts).
			Int64("next_retry_at", nextRetryAt).
			Msg("signup_risk_evaluation_technical_failure_scheduled_retry")
		return errEval
	}

	finalStatus := variables.SignupRiskStatusApproved
	if assessment.ShouldSilentQuarantine {
		finalStatus = variables.SignupRiskStatusRejected
	}

	updated, errFin := postgres.FuncFinalizeSignupRiskDecision(
		ctx,
		row.UserID,
		finalStatus,
		assessment.RiskScore,
		assessment.Signals,
		assessment.SubnetPrefix,
		row.Attempts+1,
		0,
		"",
		nowMs,
	)
	if errFin != nil {
		numan_log.Error(ctx).Err(errFin).Dep(numan_log.DepPostgres).Worker("signup_risk_worker").TargetUserID(row.UserID).Msg("signup_risk_finalize_decision_error")
		return errFin
	}
	if !updated {
		// Un autre worker a déjà finalisé de manière concurrente (idempotent).
		return nil
	}

	if errL1 := cache_service.SetSignupRiskStatusL1(ctx, row.UserID, finalStatus); errL1 != nil {
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).Worker("signup_risk_worker").TargetUserID(row.UserID).Msg("signup_risk_status_l1_sync_failed")
	}

	if finalStatus == variables.SignupRiskStatusRejected {
		anti_ban_service.RaiseModerationEvasionAlert(ctx, row.UserID, assessment.RiskScore, assessment.Signals, "async_signup_risk_rejected")
		// Abaissement du TrustScore en quarantaine silencieuse dans le Speed Cache L1
		if uLite, errLite := cache_service.GetUserLite(ctx, row.UserID); errLite == nil && uLite.ID > 0 {
			uLite.TrustScore = variables.TrustScoreSilentQuarantine
			_ = cache_service.UpdateUserLiteInSpeedCache(ctx, uLite)
		}
		numan_log.Warn(ctx).
			Worker("signup_risk_worker").
			TargetUserID(row.UserID).
			Int("risk_score", assessment.RiskScore).
			Msg("signup_risk_evaluation_rejected")
		return nil
	}

	numan_log.Info(ctx).
		Worker("signup_risk_worker").
		TargetUserID(row.UserID).
		Int("risk_score", assessment.RiskScore).
		Msg("signup_risk_evaluation_approved")
	return nil
}
