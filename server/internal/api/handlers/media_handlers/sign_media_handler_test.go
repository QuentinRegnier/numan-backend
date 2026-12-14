package media_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/media_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSignMediaRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/media/sign", media_handlers.SignMediaHandler)
	return r
}

func TestSignMediaHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	t.Setenv("WATERMARK_HMAC_SECRET", "test-watermark-hmac-secret-32-bytes!!")
	t.Setenv("WATERMARK_SERVICE_URL", "https://media.numan.app")

	ctx := context.Background()
	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          9001,
		OwnerID:     1001,
		StoragePath: "posts/9001.avif",
		Visibility:  variables.MediaVisibilityPublic,
		CreatedAt:   now,
		UpdatedAt:   now,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         5001,
		UserID:     1001,
		Content:    "Post avec média",
		MediaIDs:   []int64{9001},
		Visibility: variables.PostVisibilityAll,
		CreatedAt:  now,
		UpdatedAt:  now,
	}))

	t.Run("200 OK signs media URL for accessible post", func(t *testing.T) {
		r := setupSignMediaRouter(int64(1001))
		body, _ := json.Marshal(media_models.SignMediaInput{MediaID: 9001, PostID: 5001})
		req := httptest.NewRequest(http.MethodPost, "/media/sign", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out media_models.SignMediaOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(9001), out.MediaID)
		assert.NotEmpty(t, out.URL)
	})

	t.Run("400 Bad Request on ambiguous post_id and conversation_id", func(t *testing.T) {
		r := setupSignMediaRouter(int64(1001))
		body, _ := json.Marshal(media_models.SignMediaInput{MediaID: 9001, PostID: 5001, ConversationID: 7001})
		req := httptest.NewRequest(http.MethodPost, "/media/sign", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.NotEmpty(t, errResp.Code)
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		r := setupSignMediaRouter(nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/media/sign", bytes.NewBufferString(`{"media_id":9001,"post_id":5001}`)))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
