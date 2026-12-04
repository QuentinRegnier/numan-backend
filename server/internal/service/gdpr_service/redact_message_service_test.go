package gdpr_service_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminRedactMessageService(t *testing.T) {
	ctx := context.Background()

	t.Run("REDACT_CONTENT audits, updates PG, marks attachments visibility=-3, and evicts L1 caches", func(t *testing.T) {
		test.SetupTestRedis(t)
		require.NoError(t, repoRedis.Messages.SetPrimitive(ctx, int64(5001), "cached-msg"))
		require.NoError(t, repoRedis.Media.SetPrimitive(ctx, int64(801), "cached-media"))

		var sawAudit, sawUpdateMsg, sawMarkMedia bool
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM messaging.messages") {
					return test.NewMockRows([]string{"attachments"}, [][]driver.Value{{[]byte(`{"media_id":801}`)}}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				switch {
				case strings.Contains(query, "compliance.vault_access_audit"):
					sawAudit = true
				case strings.Contains(query, "UPDATE messaging.messages"):
					sawUpdateMsg = true
					assert.Contains(t, query, "media_unavailable")
				case strings.Contains(query, "UPDATE content.media SET visibility = -3"):
					sawMarkMedia = true
				}
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.AdminRedactMessageService(ctx, 1, gdpr_models.AdminRedactMessageInput{
			ConversationID:   300,
			MessageID:        5001,
			LegalBasisRef:    "DPO-ART17-2026-01",
			RedactMode:       gdpr_models.RedactModeContent,
			PurgeAttachments: true,
		})
		require.NoError(t, err)
		assert.True(t, sawAudit)
		assert.True(t, sawUpdateMsg)
		assert.True(t, sawMarkMedia)
		assert.Equal(t, gdpr_models.RedactModeContent, out.RedactMode)
		assert.Equal(t, 1, out.AttachmentsPurged)

		_, errMsg := repoRedis.Messages.GetBytes(ctx, int64(5001))
		assert.Error(t, errMsg, "redacted message must be evicted from L1")
		_, errMed := repoRedis.Media.GetBytes(ctx, int64(801))
		assert.Error(t, errMed, "purged attachment media must be evicted from L1")
	})

	t.Run("HARD_DELETE_MESSAGE audits, enqueues ActionHardDelete TargetAll, and removes from L1 + MessagesIndex", func(t *testing.T) {
		test.SetupTestRedis(t)
		require.NoError(t, repoRedis.Messages.SetPrimitive(ctx, int64(5002), "cached-msg"))
		require.NoError(t, repoRedis.MessagesIndex.ZAdd(ctx, int64(300), 1700000000, "5002"))

		var sawAudit, sawMarkMedia bool
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM messaging.messages") {
					return test.NewMockRows([]string{"attachments"}, [][]driver.Value{{[]byte(`{"media_ids":[901,902]}`)}}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "compliance.vault_access_audit") {
					sawAudit = true
				}
				if strings.Contains(query, "UPDATE content.media SET visibility = -3") {
					sawMarkMedia = true
				}
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.AdminRedactMessageService(ctx, 1, gdpr_models.AdminRedactMessageInput{
			ConversationID:   300,
			MessageID:        5002,
			LegalBasisRef:    "DPO-ART17-2026-02",
			RedactMode:       gdpr_models.RedactModeHardDelete,
			PurgeAttachments: true,
		})
		require.NoError(t, err)
		assert.True(t, sawAudit)
		assert.True(t, sawMarkMedia)
		assert.Equal(t, gdpr_models.RedactModeHardDelete, out.RedactMode)
		assert.Equal(t, 2, out.AttachmentsPurged)

		_, errMsg := repoRedis.Messages.GetBytes(ctx, int64(5002))
		assert.Error(t, errMsg)
		members, _ := repoRedis.MessagesIndex.ZRange(ctx, int64(300), 0, -1)
		assert.Empty(t, members)

		// Verify ActionHardDelete event was enqueued to Write-Behind queue
		shards := make([]int, repoRedis.QueueShards)
		for i := range shards {
			shards[i] = i
		}
		events, errPop := repoRedis.PopSmartBatchBlockingMulti(ctx, shards, 10)
		require.NoError(t, errPop)
		foundHardDelete := false
		for _, ev := range events {
			if ev.Type == repoRedis.EntityMessage && ev.Action == repoRedis.ActionHardDelete && ev.ID == 5002 && ev.Targets == repoRedis.TargetAll {
				foundHardDelete = true
			}
		}
		assert.True(t, foundHardDelete, "expected EntityMessage ActionHardDelete TargetAll event in Write-Behind queue")
	})

	t.Run("fails closed if audit fails", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			if strings.Contains(query, "compliance.vault_access_audit") {
				return nil, errors.New("audit db unavailable")
			}
			return driver.RowsAffected(1), nil
		})

		_, err := gdpr_service.AdminRedactMessageService(ctx, 1, gdpr_models.AdminRedactMessageInput{
			ConversationID: 300,
			MessageID:      5003,
			LegalBasisRef:  "DPO-ART17-2026-03",
			RedactMode:     gdpr_models.RedactModeContent,
		})
		require.Error(t, err)
	})

	t.Run("returns 404 NotFound when message does not exist", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM messaging.messages") {
					return nil, sql.ErrNoRows
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		_, err := gdpr_service.AdminRedactMessageService(ctx, 1, gdpr_models.AdminRedactMessageInput{
			ConversationID: 300,
			MessageID:      999999,
			LegalBasisRef:  "DPO-ART17-2026-04",
			RedactMode:     gdpr_models.RedactModeContent,
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeNotFound, appErr.Code)
	})
}
