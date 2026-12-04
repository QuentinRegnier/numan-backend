package conversation_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/conversation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertConvServiceError(t *testing.T, err error, status int, code string) {
	t.Helper()
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok, "expected *numan_error.AppError, got %T", err)
	assert.Equal(t, status, appErr.HTTPStatus)
	assert.Equal(t, code, appErr.Code)
	innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
	assert.False(t, innerIsAppErr, "AppError must not double-wrap another AppError")
	assert.Nil(t, innerAppErr)
}

func TestConversationServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Seed a private community group so we can also test JoinGroup 403 precedence vs validation
	seedConv := conversation_models.ConversationPayload{
		ID:    8001,
		Type:  variables.ConversationTypeGroup,
		Title: "Private Group",
		State: variables.ConversationStateActive,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, seedConv))

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// 1. CreateConversation invalid inputs & 403 preservation for communities
	_, err = conversation_service.CreateConversation(ctx, 0, conversation_models.CreateConversationInput{
		Type:           variables.ConversationTypeDirect,
		ParticipantIDs: []int64{2},
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.CreateConversation(ctx, 1, conversation_models.CreateConversationInput{
		Type:           variables.ConversationTypeGroup,
		Title:          strings.Repeat("a", 101),
		ParticipantIDs: []int64{2},
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.CreateConversation(ctx, 1, conversation_models.CreateConversationInput{
		Type:           variables.ConversationTypeCommunityPriv,
		Title:          "Comm",
		ParticipantIDs: []int64{2},
	})
	assertConvServiceError(t, err, http.StatusForbidden, numan_error.CodeForbidden)

	// 2. CreateCommunity invalid inputs
	_, err = conversation_service.CreateCommunity(ctx, 1, conversation_models.CreateCommunityInput{
		Title: "ab",
		Lang:  "fr",
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.CreateCommunity(ctx, 1, conversation_models.CreateCommunityInput{
		Title: "Valid Comm",
		Lang:  "",
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.CreateCommunity(ctx, 1, conversation_models.CreateCommunityInput{
		Title: "Valid Comm",
		Lang:  "xx",
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.CreateCommunity(ctx, 1, conversation_models.CreateCommunityInput{
		Title:        "Valid Comm",
		Lang:         "fr",
		ExternalLink: models.ExternalLinks{URL: "javascript:alert(1)"},
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// 3. UpdateConversation invalid inputs
	_, err = conversation_service.UpdateConversation(ctx, 1, 0, conversation_models.UpdateConversationInput{
		ConversationID: 0,
		Title:          "New",
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.UpdateConversation(ctx, 1, 8001, conversation_models.UpdateConversationInput{
		ConversationID: 8001,
		Title:          strings.Repeat("é", 101),
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// 4. AddMembersToConversation invalid inputs
	_, err = conversation_service.AddMembersToConversation(ctx, 1, conversation_models.AddMemberInput{
		ConversationID: 8001,
		ParticipantIDs: nil,
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.AddMembersToConversation(ctx, 1, conversation_models.AddMemberInput{
		ConversationID: 8001,
		ParticipantIDs: []int64{2, -1},
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// 5. JoinGroup invalid inputs + 403 invite-required preservation
	_, err = conversation_service.JoinGroup(ctx, 1, conversation_models.JoinGroupInput{
		ConversationID: 8001,
		Internal:       true,
		External:       true,
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.JoinGroup(ctx, 1, conversation_models.JoinGroupInput{
		ConversationID: 8001,
	})
	assertConvServiceError(t, err, http.StatusForbidden, numan_error.CodeForbidden)

	// 6. LeaveConversation / Pin / Unpin / MarkConversationAsRead invalid inputs
	_, err = conversation_service.LeaveConversation(ctx, 1, conversation_models.LeaveConversationInput{ConversationID: 0})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.TogglePinConversation(ctx, 1, conversation_models.PinConversationInput{ConversationID: 0})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.UnpinConversation(ctx, 1, conversation_models.UnpinConversationInput{ConversationID: -1})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.MarkConversationAsRead(ctx, 1, 0)
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// 7. Queries: GetConversations, GetUserConversationsPaginated, GetConversationMembers, GetWatermarks, SuggestContacts
	_, err = conversation_service.GetConversations(ctx, 1, conversation_models.GetConversationsInput{ConversationIDs: nil})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.GetUserConversationsPaginated(ctx, 1, conversation_models.GetUserConversationsInput{Limit: 101})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.GetConversationMembers(ctx, 1, member_models.GetConversationMembersInput{ConversationID: 0})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.GetWatermarks(ctx, 1, conversation_models.GetWatermarksInput{ConversationID: 0})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = conversation_service.SuggestContacts(ctx, 1, conversation_models.SuggestInput{Intent: "bad_intent"})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// Verify no Redis side effects or queued DB writes occurred
	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestConversationServices_ErrorPaths_NoDoubleWrap(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	now := domain.NowMillis()
	convID := int64(8501)
	callerID := int64(501)

	// Seed an active member with no matching conversation in cache
	member := member_models.MemberPayload{
		ID:             9501,
		ConversationID: convID,
		UserID:         callerID,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(variables.ConversationTypeGroup),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member))

	// Seed a moderator caller for CreateCommunity owner-missing test
	require.NoError(t, repoRedis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{
		ID:       callerID,
		Username: "mod_caller",
		Grade:    variables.UserGradeModerator,
	}))

	// 1. AddMembersToConversation: missing conversation returns 404 without double-wrapping
	_, err := conversation_service.AddMembersToConversation(ctx, callerID, conversation_models.AddMemberInput{
		ConversationID: convID,
		ParticipantIDs: []int64{502},
	})
	assertConvServiceError(t, err, http.StatusNotFound, numan_error.CodeNotFound)

	// 2. LeaveConversation: missing conversation returns 404 without double-wrapping
	_, err = conversation_service.LeaveConversation(ctx, callerID, conversation_models.LeaveConversationInput{
		ConversationID: convID,
	})
	assertConvServiceError(t, err, http.StatusNotFound, numan_error.CodeNotFound)

	// 3. MarkConversationAsRead: missing conversation returns 404 without double-wrapping
	_, err = conversation_service.MarkConversationAsRead(ctx, callerID, convID)
	assertConvServiceError(t, err, http.StatusNotFound, numan_error.CodeNotFound)

	// 4. CreateCommunity & CreateConversation: when Postgres is uninitialized, GetUserLite 500 DATABASE_ERROR propagates without double-wrapping
	_, err = conversation_service.CreateCommunity(ctx, 999999, conversation_models.CreateCommunityInput{
		Title: "Valid Comm",
		Lang:  "fr",
	})
	assertConvServiceError(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)

	// With MockDB returning empty rows, missing users cleanly map to 404/400 without double-wrapping
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	_, err = conversation_service.CreateCommunity(ctx, 999999, conversation_models.CreateCommunityInput{
		Title: "Valid Comm",
		Lang:  "fr",
	})
	assertConvServiceError(t, err, http.StatusNotFound, numan_error.CodeNotFound)

	_, err = conversation_service.CreateCommunity(ctx, callerID, conversation_models.CreateCommunityInput{
		Title:   "Valid Comm",
		Lang:    "fr",
		OwnerID: 999998,
	})
	assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// 5. CreateConversation (DM): missing target user returns 404 without double-wrapping
	_, err = conversation_service.CreateConversation(ctx, callerID, conversation_models.CreateConversationInput{
		Type:           variables.ConversationTypeDirect,
		ParticipantIDs: []int64{999997},
	})
	assertConvServiceError(t, err, http.StatusNotFound, numan_error.CodeNotFound)

	// 6. GetWatermarks: active member with healthy Redis returns empty map; Redis HGETALL failure propagates CodeCacheError without double-wrapping
	wmOut, err := conversation_service.GetWatermarks(ctx, callerID, conversation_models.GetWatermarksInput{
		ConversationID: convID,
	})
	require.NoError(t, err)
	assert.Empty(t, wmOut.Watermarks)

	mr.SetFailCmd("HGETALL", numan_error.New("simulated hgetall failure"))
	_, err = conversation_service.GetWatermarks(ctx, callerID, conversation_models.GetWatermarksInput{
		ConversationID: convID,
	})
	assertConvServiceError(t, err, http.StatusInternalServerError, numan_error.CodeCacheError)
	mr.SetFailCmd("HGETALL", nil)

	// 7. Write-behind EnqueueDB failure (RPUSH) propagates *AppError without double-wrapping
	pinnedMember := member
	pinnedMember.Settings.Pinned = 0
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, pinnedMember))

	mr.SetFailCmd("RPUSH", numan_error.New("simulated write-behind failure"))
	defer mr.SetFailCmd("RPUSH", nil)

	_, err = conversation_service.CreateConversation(ctx, callerID, conversation_models.CreateConversationInput{
		Type:           variables.ConversationTypeGroup,
		Title:          "Offline Group",
		ParticipantIDs: []int64{502},
	})
	assertConvServiceError(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)

	_, err = conversation_service.UnpinConversation(ctx, callerID, conversation_models.UnpinConversationInput{
		ConversationID: convID,
	})
	assertConvServiceError(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
}
