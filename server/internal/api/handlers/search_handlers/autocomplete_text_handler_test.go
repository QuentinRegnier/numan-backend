package search_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutocompleteTextHandler(t *testing.T) {
	t.Run("200_returns_matching_users_and_communities", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 501, Username: "alice_dev", Grade: variables.UserGradeUser, TrustScore: 0.90,
		}))

		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewBufferString(`{"query":"alice","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var out search_models.AutocompleteTextOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Users.Users, 1)
		assert.Equal(t, int64(501), out.Users.Users[0].User.ID)
		assert.NotNil(t, out.Communities.Communities)
	})

	t.Run("200_batch_hydrates_user_and_community_avatars_and_presence", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()

		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 601, Username: "dev_alpha", ProfilePictureID: 9001, Grade: variables.UserGradeUser, TrustScore: 0.90,
		}))
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 602, Username: "dev_beta", ProfilePictureID: 9002, Grade: variables.UserGradeCertified, TrustScore: 0.95,
		}))
		require.NoError(t, cache_service.MarkUserOnline(ctx, 602))

		require.NoError(t, cache_service.StoreCommunityLiteInSpeedCache(ctx, lite_models.CommunityLiteRequest{
			ID: 701, Name: "dev_club", Description: "Devs", ProfilePictureID: 9003, MemberCount: 120,
		}))

		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 9001, OwnerID: 601, StoragePath: "avatars/9001.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: 1700000000000,
		}))
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 9002, OwnerID: 602, StoragePath: "avatars/9002.avif", Visibility: variables.MediaVisibilityQuarantine, CreatedAt: 1700000000000,
		}))
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 9003, OwnerID: 701, StoragePath: "avatars/9003.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: 1700000000000,
		}))

		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewBufferString(`{"query":"dev","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var out search_models.AutocompleteTextOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))

		require.Len(t, out.Users.Users, 2)
		assert.Equal(t, int64(601), out.Users.Users[0].User.ID)
		assert.False(t, out.Users.Users[0].IsOnline)
		assert.Equal(t, int64(9001), out.Users.Users[0].Avatar.MediaID)
		assert.NotEmpty(t, out.Users.Users[0].Avatar.URL)

		assert.Equal(t, int64(602), out.Users.Users[1].User.ID)
		assert.True(t, out.Users.Users[1].IsOnline)
		// Quarantined media must be blocked
		assert.Equal(t, int64(0), out.Users.Users[1].Avatar.MediaID)
		assert.Empty(t, out.Users.Users[1].Avatar.URL)

		require.Len(t, out.Communities.Communities, 1)
		assert.Equal(t, int64(701), out.Communities.Communities[0].ID)
		assert.Equal(t, int64(9003), out.Communities.Communities[0].Avatar.MediaID)
		assert.NotEmpty(t, out.Communities.Communities[0].Avatar.URL)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(0)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewBufferString(`{"query":"alice","limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusUnauthorized, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
	})

	t.Run("400_invalid_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewBufferString(`{bad`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
