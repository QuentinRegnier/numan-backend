package repost_models_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestViaRepostID_ValidationAcrossInteractions(t *testing.T) {
	validID := int64(12345)
	zeroID := int64(0)
	negID := int64(-7)

	// LikePostInput
	assert.NoError(t, (&like_models.LikePostInput{PostID: 1, Action: "like"}).Validate())
	assert.NoError(t, (&like_models.LikePostInput{PostID: 1, Action: "like", ViaRepostID: &validID}).Validate())
	errLikeZero := (&like_models.LikePostInput{PostID: 1, Action: "like", ViaRepostID: &zeroID}).Validate()
	require.Error(t, errLikeZero)
	appErr, ok := numan_error.AsAppError(errLikeZero)
	require.True(t, ok)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)

	// CreateCommentInput
	assert.NoError(t, (&comment_models.CreateCommentInput{PostID: 1, Content: "Super post"}).Validate())
	assert.NoError(t, (&comment_models.CreateCommentInput{PostID: 1, Content: "Super post", ViaRepostID: &validID}).Validate())
	assert.Error(t, (&comment_models.CreateCommentInput{PostID: 1, Content: "Super post", ViaRepostID: &negID}).Validate())

	// TelemetryEvent
	assert.NoError(t, (&telemetry_models.TelemetryEvent{PostID: 1, DwellTimeMs: 2000}).Validate())
	assert.NoError(t, (&telemetry_models.TelemetryEvent{PostID: 1, DwellTimeMs: 2000, ViaRepostID: &validID}).Validate())
	assert.Error(t, (&telemetry_models.TelemetryEvent{PostID: 1, DwellTimeMs: 2000, ViaRepostID: &zeroID}).Validate())

	// Repost models
	assert.NoError(t, (&repost_models.CreateRepostInput{PostID: 1}).Validate())
	assert.Error(t, (&repost_models.CreateRepostInput{PostID: -1}).Validate())
	assert.NoError(t, (&repost_models.DeleteRepostInput{PostID: 1}).Validate())
	assert.Error(t, (&repost_models.DeleteRepostInput{PostID: 0}).Validate())
	assert.NoError(t, (&repost_models.GetUserRepostsInput{TargetUserID: 1, Limit: 20, Offset: 0}).Validate())
	assert.Error(t, (&repost_models.GetUserRepostsInput{TargetUserID: 1, Limit: 200, Offset: 0}).Validate())
}
