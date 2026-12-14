package feed_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/feed_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/feed_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupFeedTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/feed/get", feed_handlers.GetFeedHandler)
	r.POST("/feed/get/force", feed_handlers.GetFeedHandler)
	return r
}

func TestGetFeedHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	t.Cleanup(algorithm_service.WaitPendingAsyncWarmups)

	ctx := context.Background()
	nowMs := domain.NowMillis()
	callerID := int64(90001)

	userVec := make([]float32, variables.VectorDimTotal)
	userVec[0] = 1.0
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:                   callerID,
		UserID:               callerID,
		DisplayAndContent:    user_settings_models.DisplayAndContentSettings{Language: variables.LangFR},
		TelemetryVector:      userVec,
		TelemetryTags:        []string{"golang"},
		TelemetryTimestamp:   nowMs,
		TelemetryLangWeights: map[int]float64{variables.LangFR: 1.0},
		CreatedAt:            nowMs,
		UpdatedAt:            nowMs,
	}))
	require.NoError(t, cache_service.SetTelemetryProfile(ctx, callerID, lite_models.TelemetryProfileLite{
		Vector:          userVec,
		TopTags:         []string{"golang"},
		ConfidenceScore: 0.65,
		TimestampMs:     nowMs,
		LangWeights:     map[int]float64{variables.LangFR: 1.0},
	}))
	require.NoError(t, redis.UserRepostsIndex.ZAdd(ctx, callerID, 0, variables.UserRepostsEmptyMarker))

	type contentVecPayload struct {
		Vector        []float32 `json:"v"`
		LSHHash       uint32    `json:"lsh"`
		AuthorID      int64     `json:"author_id"`
		PriorityLevel int       `json:"priority"`
	}
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: 1, Username: "author_1", Grade: variables.UserGradeUser, TrustScore: 0.85}))
	require.NoError(t, cache_service.UpdateRelationState(ctx, 1, callerID, variables.RelationStateFriend, nowMs))
	require.NoError(t, redis.HashtagLeaderboard.ZAdd(ctx, variables.HashtagLeaderboardSubKey(variables.LangFR), 100, "golang"))
	for i := int64(0); i < 60; i++ {
		pid := int64(50001) + i
		cid := int64(800001) + i
		post := post_models.PostPayload{
			ID: pid, UserID: 1, Content: "Post feed test #golang", Hashtags: []string{"golang"},
			Visibility: variables.PostVisibilityAll, LikeCount: 25, CommentCount: 1, ViewCount: 200, Lang: variables.LangFR,
			Vector: userVec, CreatedAt: nowMs - 3600000 - i*1000, UpdatedAt: nowMs - 3600000 - i*1000,
		}
		cache_service.UpdatePostRecommendationScore(ctx, post)
		require.NoError(t, redis.ContentVectors.SetObject(ctx, pid, contentVecPayload{Vector: userVec, LSHHash: 0, AuthorID: 1, PriorityLevel: 0}))
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))
		require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
			ID: cid, PostID: pid, UserID: 1, Content: "Super post !", LikeCount: 3,
			CreatedAt: domain.NowTime().UTC().Format(time.RFC3339), UpdatedAt: domain.NowTime().UTC().Format(time.RFC3339),
		}))
		require.NoError(t, redis.PostComments.ZAdd(ctx, pid, float64(nowMs-3600000), strconv.FormatInt(cid, 10)))
	}
	require.NoError(t, redis.FeedsMailbox.ZAdd(ctx, callerID, float64(nowMs-3600000), "50001:1"))

	t.Run("200 OK returns feed payload", func(t *testing.T) {
		r := setupFeedTestRouter(callerID)
		body, _ := json.Marshal(feed_models.GetFeedInput{LastSeenIndex: 0, Force: false})
		req := httptest.NewRequest(http.MethodPost, "/feed/get", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out feed_models.GetFeedOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotNil(t, out.Posts)
	})

	t.Run("200 OK on /feed/get/force", func(t *testing.T) {
		r := setupFeedTestRouter(callerID)
		body, _ := json.Marshal(feed_models.GetFeedInput{LastSeenIndex: 0, Force: true})
		req := httptest.NewRequest(http.MethodPost, "/feed/get/force", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request on malformed JSON", func(t *testing.T) {
		r := setupFeedTestRouter(callerID)
		req := httptest.NewRequest(http.MethodPost, "/feed/get", bytes.NewBufferString(`{invalid`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeInvalidPayload, errResp.Code)
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		r := setupFeedTestRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/feed/get", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
