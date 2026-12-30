package cache_service

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// SetSignupRiskStatusL1 synchronise le miroir L1 Tier 1 Core (TTL=0) du statut EvaluateSignupRisk (NL-6).
func SetSignupRiskStatusL1(ctx context.Context, userID int64, status int) error {
	if userID <= 0 || redis.SignupRiskStatus == nil || !redis.SignupRiskStatus.IsReady() {
		return nil
	}
	return redis.SignupRiskStatus.SetPrimitive(ctx, strconv.FormatInt(userID, 10), strconv.Itoa(status))
}

// GetSignupRiskStatusCascade résout le statut autoritaire d'évaluation d'inscription (NL-6) :
// 1. L1 Tier 1 Core Redis (O(1), TTL=0) — accélérateur de lecture uniquement.
// 2. Fallback PostgreSQL L3 (source durable de vérité) + réhydratation L1.
// 3. Comportement fail-closed : si L1 et L3 ne permettent pas de prouver le statut, retourne 503.
func GetSignupRiskStatusCascade(ctx context.Context, userID int64) (int, error) {
	if userID <= 0 {
		return variables.SignupRiskStatusMissing, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Identifiant utilisateur invalide.",
			nil,
		)
	}

	if redis.SignupRiskStatus != nil && redis.SignupRiskStatus.IsReady() {
		st64, err := redis.SignupRiskStatus.GetInt64(ctx, strconv.FormatInt(userID, 10))
		if err == nil {
			st := int(st64)
			if st >= variables.SignupRiskStatusPending && st <= variables.SignupRiskStatusFailed {
				return st, nil
			}
		} else if err != redis.ErrNotFound {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("signup_risk_status_l1_read_failed")
		}
	}

	if pgInfra.ReadDB() == nil {
		return variables.SignupRiskStatusMissing, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Vérification anti-fraude temporairement indisponible.",
			numan_error.New("signup risk status unavailable: L1 miss and PostgreSQL not initialized"),
		)
	}

	rec, errPg := postgres.FuncGetSignupRiskStatus(ctx, userID)
	if errPg != nil {
		return variables.SignupRiskStatusMissing, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Vérification anti-fraude temporairement indisponible.",
			errPg,
		)
	}
	if !rec.Found {
		return variables.SignupRiskStatusMissing, nil
	}

	if errSet := SetSignupRiskStatusL1(ctx, userID, rec.Status); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("signup_risk_status_l1_rehydrate_failed")
	}
	return rec.Status, nil
}

// EnqueueSignupRiskStream publie un signal de réveil sur le Redis Stream Tier 1 Core (NL-6).
// En cas d'erreur temporaire sur le Stream, le sweeper périodique PostgreSQL assure la reprise durable.
func EnqueueSignupRiskStream(ctx context.Context, userID int64) error {
	return redis.XAddSignupRiskEval(ctx, userID)
}
