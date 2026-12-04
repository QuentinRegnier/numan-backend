package moderation_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTakedownContentHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedis(t)
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	r := gin.New()
	r.POST("/moderation/content/takedown", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		moderation_handlers.TakedownContentHandler(c)
	})

	// 1. Invalid JSON -> 400
	reqBad := httptest.NewRequest(http.MethodPost, "/moderation/content/takedown", bytes.NewBufferString(`{"target_id":0}`))
	reqBad.Header.Set("Content-Type", "application/json")
	wBad := httptest.NewRecorder()
	r.ServeHTTP(wBad, reqBad)
	assert.Equal(t, http.StatusBadRequest, wBad.Code)

	// 2. Valid takedown -> 200
	body, err := json.Marshal(moderation_models.TakedownContentInput{
		TargetType: variables.ReportTargetPost,
		TargetID:   12345,
		Reason:     "Contenu illicite vérifié",
	})
	require.NoError(t, err)
	reqOK := httptest.NewRequest(http.MethodPost, "/moderation/content/takedown", bytes.NewReader(body))
	reqOK.Header.Set("Content-Type", "application/json")
	wOK := httptest.NewRecorder()
	r.ServeHTTP(wOK, reqOK)
	assert.Equal(t, http.StatusOK, wOK.Code)

	var out moderation_models.TakedownContentOutput
	require.NoError(t, json.Unmarshal(wOK.Body.Bytes(), &out))
	assert.Equal(t, int64(12345), out.TargetID)
}
