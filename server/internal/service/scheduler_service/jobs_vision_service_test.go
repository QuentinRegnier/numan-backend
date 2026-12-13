package scheduler_service_test

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterVisionJobs_DefinitionsAndManualTrigger(t *testing.T) {
	_ = test.SetupTestRedis(t)
	_ = test.SetupTestMinioPools(t)
	vision_service.SetPDQExtractor(nil)
	t.Setenv("VISION_WORKER_URL", "")

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_list_legacy_media_without_blob"):
			return test.NewMockRows([]string{"id", "owner_id", "storage_path", "visibility", "created_at"}, nil), nil
		case strings.Contains(query, "content.func_list_active_blobs_for_integrity"):
			return test.NewMockRows([]string{"id", "sha256", "storage_path", "size_bytes"}, nil), nil
		case strings.Contains(query, "content.func_get_vision_indexing_debt"):
			return test.NewMockRows([]string{
				"sha256_backlog_count", "sha256_oldest_age_ms",
				"pdq_backlog_count", "pdq_oldest_age_ms",
				"orb_backlog_count", "orb_oldest_age_ms",
				"quarantined_count", "indexed_pdq_count", "indexed_orb_count",
			}, [][]driver.Value{{int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0)}}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, nil)

	eng := scheduler_service.NewEngine("dc-eu-1", scheduler_service.DefaultRegimeConfig(), nil)
	scheduler_service.RegisterVisionJobs(eng)

	ov := eng.StatusSnapshot(context.Background())
	require.Len(t, ov.Jobs, 5)

	cats := make(map[string]string, len(ov.Jobs))
	regimes := make(map[string]scheduler_models.Regime, len(ov.Jobs))
	for _, j := range ov.Jobs {
		cats[j.Name] = j.Category
		regimes[j.Name] = j.MinRegime
	}
	assert.Equal(t, "vision", cats["media.compute_sha256"])
	assert.Equal(t, scheduler_models.RegimeModerate, regimes["media.compute_sha256"])
	assert.Equal(t, scheduler_models.RegimeModerate, regimes["media.compute_pdq"])
	assert.Equal(t, scheduler_models.RegimeIdle, regimes["media.extract_orb"])
	assert.Equal(t, scheduler_models.RegimeDeepIdle, regimes["media.rebuild_visual_index"])
	assert.Equal(t, scheduler_models.RegimeDeepIdle, regimes["media.verify_blob_integrity"])
}
