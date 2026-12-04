package admin_handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminHardBanHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	r := gin.New()
	r.POST("/admin/moderation/hard-ban", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		AdminHardBanHandler(c)
	})

	body, err := json.Marshal(admin_models.AdminHardBanInput{
		TargetUserID:    7010,
		Reason:          "Violation extrême des CGU",
		CGUFeedbackNote: "Compte banni définitivement",
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/admin/moderation/hard-ban", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	var res admin_models.AdminHardBanOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
	assert.True(t, res.Banned)
	assert.Equal(t, variables.TrustScoreHardBan, res.TrustScore)
	assert.Equal(t, int64(7010), res.TargetUserID)
}
