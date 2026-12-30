package sync_handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncActivityFastJSON_ByteForByteParityWithEncodingJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)

	batch100 := make([]notification_models.NotificationView, 100)
	for i := range batch100 {
		var commID int64
		if i%5 == 0 {
			commID = int64(7000 + i)
		}
		batch100[i] = notification_models.NotificationView{
			ID:                     int64(200001 + i),
			Type:                   "post_like",
			TargetID:               int64(500001 + i),
			IsRead:                 i%2 == 0,
			CreatedAt:              1735000000000 - int64(i*1000),
			ActorID:                int64(100001 + i),
			ActorUsername:          "user_" + strconv.Itoa(i),
			ActorAvatar:            media_models.MediaView{MediaID: int64(300001 + i), URL: "https://cdn.numan.app/m?a=1&b=2"},
			ActorAvatarCommunityID: commID,
		}
	}

	cases := []struct {
		name string
		out  sync_models.SyncActivityOutput
	}{
		{
			name: "no_update_empty",
			out:  sync_models.SyncActivityOutput{NeedUpdate: false, ServerUpdated: 1735000000000},
		},
		{
			name: "need_update_true_empty_slice",
			out:  sync_models.SyncActivityOutput{NeedUpdate: true, ServerUpdated: 0, Notifications: []notification_models.NotificationView{}},
		},
		{
			name: "single_with_special_chars_html_unicode_and_invalid_utf8",
			out: sync_models.SyncActivityOutput{
				NeedUpdate:    true,
				ServerUpdated: 1735000000999,
				Notifications: []notification_models.NotificationView{
					{
						ID:            9001,
						Type:          "quote\"\\/\n\r\t\b\f\x00\x1f<script>&",
						TargetID:      42,
						IsRead:        true,
						CreatedAt:     1735000000999,
						ActorID:       2002,
						ActorUsername: "héllo_\u2028_\u2029_🚀_\xff",
						ActorAvatar: media_models.MediaView{
							MediaID: 777,
							URL:     "https://cdn.example.com/a.avif?sig=1&exp=2<tag>",
						},
						ActorAvatarCommunityID: 88,
					},
					{
						ID:            9002,
						Type:          "new_follower",
						TargetID:      0,
						IsRead:        false,
						CreatedAt:     1735000000100,
						ActorID:       2003,
						ActorUsername: "plain_user",
						ActorAvatar:   media_models.MediaView{},
					},
				},
			},
		},
		{
			name: "batch_100_notifications",
			out: sync_models.SyncActivityOutput{
				NeedUpdate:    true,
				ServerUpdated: 1735000000000,
				Notifications: batch100,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expected, err := json.Marshal(tc.out)
			require.NoError(t, err)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			writeSyncActivityOutputFast(c, http.StatusOK, tc.out)

			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, pkg.JSONContentType, w.Header().Get("Content-Type"))
			assert.Equal(t, string(expected), w.Body.String())
		})
	}
}
