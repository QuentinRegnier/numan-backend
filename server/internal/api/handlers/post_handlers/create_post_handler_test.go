package post_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreatePostHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedPostL1(t, 5200, 1001)
	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetMediaInObjectCache(context.Background(), media_models.MediaPayload{
		ID: 9501, OwnerID: 1001, StoragePath: "posts/9501.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
	}))

	t.Run("200/201 creates post", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		body, _ := json.Marshal(post_models.CreatePostInput{
			Content:    "Nouvelle publication Numan !",
			Hashtags:   []string{"numan", "golang"},
			MediaIDs:   []int64{9501},
			Visibility: variables.PostVisibilityAll,
			LangISO:    "fr",
		})
		req := httptest.NewRequest(http.MethodPost, "/posts/set", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.True(t, w.Code == http.StatusOK || w.Code == http.StatusCreated, "code=%d body=%s", w.Code, w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/posts/set", bytes.NewBufferString(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupPostTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/posts/set", bytes.NewBufferString(`{"content":"hi"}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
