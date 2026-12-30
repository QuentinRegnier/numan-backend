package postgres

import (
	"context"
	"database/sql"
	"net/http"

	json "github.com/goccy/go-json"
	"github.com/lib/pq"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// SignupRiskEvalContext contient le snapshot minimal et déterministe nécessaire pour
// réévaluer le risque anti-ban-evasion de manière asynchrone et récupérable après redémarrage (NL-6).
type SignupRiskEvalContext struct {
	IP             string         `json:"ip"`
	UserAgentHash  string         `json:"ua_hash"`
	Platform       string         `json:"platform"`
	HardwareIDHash string         `json:"hardware_id_hash"`
	AttVerified    bool           `json:"att_verified"`
	DeviceInfo     map[string]any `json:"device_info,omitempty"`
}

// SignupRiskEvalRow représente une ligne en attente ou en reprise tirée depuis PostgreSQL.
type SignupRiskEvalRow struct {
	UserID      int64
	Status      int
	EvalContext SignupRiskEvalContext
	Attempts    int
	MaxAttempts int
}

// SignupRiskStatusRecord représente l'état courant autoritaire d'une évaluation d'inscription.
type SignupRiskStatusRecord struct {
	Found       bool
	Status      int
	RiskScore   int
	Attempts    int
	NextRetryAt int64
	UpdatedAt   int64
}

// FuncUpsertSignupRiskPending enregistre de manière durable et idempotente une évaluation
// à l'état pending (0) dans auth.signup_risk_evaluations.
func FuncUpsertSignupRiskPending(ctx context.Context, userID int64, evalCtx SignupRiskEvalContext, maxAttempts int, nowMs int64) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if maxAttempts <= 0 {
		maxAttempts = variables.SignupRiskDefaultMaxAttempts
	}
	ctxJSON, errMarshal := json.Marshal(evalCtx)
	if errMarshal != nil {
		return numan_error.NewInternal(errMarshal)
	}
	const query = `SELECT auth.func_upsert_signup_risk_pending($1, $2::jsonb, $3, $4)`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, query, userID, string(ctxJSON), maxAttempts, nowMs); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'enregistrer l'évaluation anti-fraude d'inscription.",
			err,
		)
	}
	return nil
}

// FuncGetSignupRiskStatus lit le statut autoritaire d'évaluation d'un utilisateur dans PostgreSQL L3.
func FuncGetSignupRiskStatus(ctx context.Context, userID int64) (SignupRiskStatusRecord, error) {
	if pgInfra.ReadDB() == nil {
		return SignupRiskStatusRecord{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	const query = `SELECT status, risk_score, attempts, next_retry_at, updated_at FROM auth.func_get_signup_risk_status($1)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, userID)
	if err != nil {
		return SignupRiskStatusRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier le statut d'évaluation d'inscription.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_get_signup_risk_status").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	if !rows.Next() {
		if errRows := rows.Err(); errRows != nil {
			return SignupRiskStatusRecord{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Erreur de lecture du statut d'évaluation d'inscription.",
				errRows,
			)
		}
		return SignupRiskStatusRecord{Found: false, Status: variables.SignupRiskStatusMissing}, nil
	}

	var rec SignupRiskStatusRecord
	rec.Found = true
	if errScan := rows.Scan(&rec.Status, &rec.RiskScore, &rec.Attempts, &rec.NextRetryAt, &rec.UpdatedAt); errScan != nil {
		return SignupRiskStatusRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder le statut d'évaluation d'inscription.",
			errScan,
		)
	}
	return rec, nil
}

// FuncGetSignupRiskStatusForUpdateTx verrouille la ligne d'évaluation (FOR UPDATE) à l'intérieur
// d'une transaction PostgreSQL (Gate #2 obligatoire dans handlePaymentSettledTx) afin d'empêcher
// toute race condition entre une évaluation en cours et l'activation d'un entitlement.
func FuncGetSignupRiskStatusForUpdateTx(ctx context.Context, tx *sql.Tx, userID int64) (int, error) {
	if tx == nil {
		return variables.SignupRiskStatusMissing, numan_error.NewInternal(numan_error.New("nil transaction for signup risk FOR UPDATE check"))
	}
	const query = `SELECT status FROM auth.signup_risk_evaluations WHERE user_id = $1 FOR UPDATE`
	var status int
	err := tx.QueryRowContext(ctx, query, userID).Scan(&status)
	if err != nil {
		if err == sql.ErrNoRows {
			return variables.SignupRiskStatusMissing, nil
		}
		return variables.SignupRiskStatusMissing, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de verrouiller l'état d'évaluation d'inscription dans la transaction.",
			err,
		)
	}
	return status, nil
}

// FuncClaimPendingSignupRiskBatch réclame atomiquement (FOR UPDATE SKIP LOCKED + lease) un lot
// d'évaluations pending/failed arrivées à échéance pour le worker de reprise NL-6.
func FuncClaimPendingSignupRiskBatch(ctx context.Context, nowMs int64, limit int, leaseMs int64) ([]SignupRiskEvalRow, error) {
	if pgInfra.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if limit <= 0 {
		limit = 50
	}
	if leaseMs <= 0 {
		leaseMs = 30_000
	}
	const query = `SELECT user_id, status, eval_context, attempts, max_attempts FROM auth.func_claim_pending_signup_risk_batch($1, $2, $3)`
	rows, err := pgInfra.WriteDB().QueryContext(ctx, query, nowMs, limit, leaseMs)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de réclamer le lot d'évaluations anti-fraude en attente.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_claim_pending_signup_risk_batch").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	out := make([]SignupRiskEvalRow, 0, limit)
	for rows.Next() {
		var row SignupRiskEvalRow
		var rawCtx []byte
		if errScan := rows.Scan(&row.UserID, &row.Status, &rawCtx, &row.Attempts, &row.MaxAttempts); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire une évaluation anti-fraude en attente.",
				errScan,
			)
		}
		if len(rawCtx) > 0 {
			_ = json.Unmarshal(rawCtx, &row.EvalContext)
		}
		out = append(out, row)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur d'itération sur les évaluations anti-fraude.",
			errRows,
		)
	}
	return out, nil
}

// FuncLoadSignupRiskEvalByUserID charge une ligne pending/failed spécifique (déclenchée via Redis Stream).
func FuncLoadSignupRiskEvalByUserID(ctx context.Context, userID int64) (SignupRiskEvalRow, bool, error) {
	if pgInfra.ReadDB() == nil {
		return SignupRiskEvalRow{}, false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	const query = `SELECT user_id, status, eval_context, attempts, max_attempts FROM auth.signup_risk_evaluations WHERE user_id = $1`
	var row SignupRiskEvalRow
	var rawCtx []byte
	err := pgInfra.ReadDB().QueryRowContext(ctx, query, userID).Scan(&row.UserID, &row.Status, &rawCtx, &row.Attempts, &row.MaxAttempts)
	if err != nil {
		if err == sql.ErrNoRows {
			return SignupRiskEvalRow{}, false, nil
		}
		return SignupRiskEvalRow{}, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger l'évaluation anti-fraude utilisateur.",
			err,
		)
	}
	if len(rawCtx) > 0 {
		_ = json.Unmarshal(rawCtx, &row.EvalContext)
	}
	return row, true, nil
}

// FuncFinalizeSignupRiskDecision enregistre la décision finale (approved/rejected) ou l'échec technique
// retryable (failed) dans PostgreSQL de manière idempotente (ne réécrit jamais un état terminal).
func FuncFinalizeSignupRiskDecision(
	ctx context.Context,
	userID int64,
	status int,
	riskScore int,
	signals []string,
	subnetPrefix string,
	attempts int,
	nextRetryAt int64,
	lastError string,
	nowMs int64,
) (bool, error) {
	if pgInfra.WriteDB() == nil {
		return false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if signals == nil {
		signals = []string{}
	}
	const query = `SELECT auth.func_finalize_signup_risk_decision($1, $2, $3, $4, $5, $6, $7, $8, $9)`
	var updated bool
	if err := pgInfra.WriteDB().QueryRowContext(
		ctx,
		query,
		userID,
		status,
		riskScore,
		pq.Array(signals),
		subnetPrefix,
		attempts,
		nextRetryAt,
		lastError,
		nowMs,
	).Scan(&updated); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de finaliser l'évaluation anti-fraude d'inscription.",
			err,
		)
	}
	return updated, nil
}
