package worker

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSignupRiskWorker_StateTransitionsAndRecovery(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	t.Run("clean_signup_transitions_pending_to_approved", func(t *testing.T) {
		var persistedStatus int64 = -1
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_finalize_signup_risk_decision") {
				persistedStatus = args[1].Value.(int64)
				return test.NewMockRows([]string{"updated"}, [][]driver.Value{{true}}), nil
			}
			return test.NewMockRows([]string{"ok"}, nil), nil
		}, nil)

		row := postgres.SignupRiskEvalRow{
			UserID:      771001,
			Status:      variables.SignupRiskStatusPending,
			Attempts:    0,
			MaxAttempts: 5,
			EvalContext: postgres.SignupRiskEvalContext{
				IP:             "198.51.100.11",
				UserAgentHash:  "clean-ua-1",
				Platform:       "web",
				HardwareIDHash: "hw-valid-1",
				AttVerified:    true,
			},
		}

		require.NoError(t, ProcessSignupRiskEvaluation(ctx, row))
		assert.Equal(t, int64(variables.SignupRiskStatusApproved), persistedStatus)

		st, err := cache_service.GetSignupRiskStatusCascade(ctx, 771001)
		require.NoError(t, err)
		assert.Equal(t, variables.SignupRiskStatusApproved, st)
	})

	t.Run("high_risk_signup_transitions_to_rejected_without_retry", func(t *testing.T) {
		var persistedStatus int64 = -1
		var persistedNextRetry int64 = -1
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_finalize_signup_risk_decision") {
				persistedStatus = args[1].Value.(int64)
				persistedNextRetry = args[6].Value.(int64)
				return test.NewMockRows([]string{"updated"}, [][]driver.Value{{true}}), nil
			}
			return test.NewMockRows([]string{"ok"}, nil), nil
		}, nil)

		require.NoError(t, cache_service.MarkRecentBanSubnet(ctx, "203.0.113.0/24", time.Hour))

		row := postgres.SignupRiskEvalRow{
			UserID:      771002,
			Status:      variables.SignupRiskStatusPending,
			Attempts:    0,
			MaxAttempts: 5,
			EvalContext: postgres.SignupRiskEvalContext{
				IP:            "203.0.113.55",
				UserAgentHash: "bad-ua-2",
				Platform:      "android",
				AttVerified:   false,
				DeviceInfo:    map[string]any{"is_emulator": true},
			},
		}

		require.NoError(t, ProcessSignupRiskEvaluation(ctx, row))
		assert.Equal(t, int64(variables.SignupRiskStatusRejected), persistedStatus)
		assert.Equal(t, int64(0), persistedNextRetry, "rejected must never schedule infinite retries")

		st, err := cache_service.GetSignupRiskStatusCascade(ctx, 771002)
		require.NoError(t, err)
		assert.Equal(t, variables.SignupRiskStatusRejected, st)
	})

	t.Run("technical_redis_error_marks_failed_with_backoff_never_approved", func(t *testing.T) {
		var persistedStatus int64 = -1
		var persistedNextRetry int64 = 0
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_finalize_signup_risk_decision") {
				persistedStatus = args[1].Value.(int64)
				persistedNextRetry = args[6].Value.(int64)
				return test.NewMockRows([]string{"updated"}, [][]driver.Value{{true}}), nil
			}
			return test.NewMockRows([]string{"ok"}, nil), nil
		}, nil)

		restore := test.DisableTestRedis(t)
		defer restore()

		row := postgres.SignupRiskEvalRow{
			UserID:      771003,
			Status:      variables.SignupRiskStatusPending,
			Attempts:    0,
			MaxAttempts: 5,
			EvalContext: postgres.SignupRiskEvalContext{
				IP:            "198.51.100.33",
				UserAgentHash: "ua-outage",
				Platform:      "web",
			},
		}

		err := ProcessSignupRiskEvaluation(ctx, row)
		require.Error(t, err, "technical Redis failure must return error")
		assert.Equal(t, int64(variables.SignupRiskStatusFailed), persistedStatus, "technical error MUST record failed (3), never approved or rejected")
		assert.Greater(t, persistedNextRetry, int64(0), "failed state must schedule exponential backoff retry")
	})

	t.Run("pg_sweeper_recovers_pending_rows_without_redis_stream", func(t *testing.T) {
		finalized := 0
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "func_claim_pending_signup_risk_batch"):
				return test.NewMockRows(
					[]string{"user_id", "status", "eval_context", "attempts", "max_attempts"},
					[][]driver.Value{
						{int64(771004), int64(variables.SignupRiskStatusPending), []byte(`{"ip":"198.51.100.44","platform":"web","hardware_id_hash":"hw4"}`), int64(0), int64(5)},
					},
				), nil
			case strings.Contains(query, "func_finalize_signup_risk_decision"):
				finalized++
				return test.NewMockRows([]string{"updated"}, [][]driver.Value{{true}}), nil
			default:
				return test.NewMockRows([]string{"ok"}, nil), nil
			}
		}, nil)

		n := SweepPendingSignupRiskEvaluations(ctx, 10)
		assert.Equal(t, 1, n)
		assert.Equal(t, 1, finalized)
	})

	t.Run("idempotent_skip_for_already_terminal_states", func(t *testing.T) {
		calledPG := false
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			calledPG = true
			return test.NewMockRows([]string{"updated"}, [][]driver.Value{{true}}), nil
		}, nil)

		require.NoError(t, ProcessSignupRiskEvaluation(ctx, postgres.SignupRiskEvalRow{
			UserID: 771005,
			Status: variables.SignupRiskStatusApproved,
		}))
		assert.False(t, calledPG, "terminal approved row must be an idempotent no-op")
	})
}
