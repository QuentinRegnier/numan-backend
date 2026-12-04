package moderation_handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEscalateTicketHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)

	r := gin.New()
	r.POST("/admin/moderation/tickets/escalate", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeModerator)
		EscalateTicketHandler(c)
	})

	ticketID := int64(908)
	ticket := &moderation_models.ModerationTicketRecord{
		ReportID:       ticketID,
		TargetType:     variables.ReportTargetPost,
		TargetID:       108,
		State:          variables.ReportStateInProgress,
		ClaimedByModID: 3001,
		PriorityScore:  50.0,
	}
	require.NoError(t, cache_service.SaveModerationTicket(t.Context(), ticket))

	body, err := json.Marshal(moderation_models.EscalateTicketInput{
		ReportID:       ticketID,
		EscalationType: "hard_ban_request",
		Reason:         "Menace terroriste explicite et imminente",
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/admin/moderation/tickets/escalate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	var res moderation_models.ModerationTicketPublicView
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
	assert.Equal(t, variables.ReportStateEscalated, res.State)
	assert.Equal(t, "hard_ban_request", res.EscalationType)
}
