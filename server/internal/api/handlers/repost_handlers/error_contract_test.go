package repost_handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func executeHandler(t *testing.T, handler gin.HandlerFunc, userID any, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	if userID != nil {
		c.Set("userID", userID)
	}
	handler(c)
	return w
}

func assertErrorContract(t *testing.T, w *httptest.ResponseRecorder, expectedStatus int, expectedCode string) {
	t.Helper()
	assert.Equal(t, expectedStatus, w.Code)
	var resp numan_error.PublicErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, expectedCode, resp.Code)
	assert.NotEmpty(t, resp.Error)
}

func TestRepostHandlers_ErrorContracts(t *testing.T) {
	handlers := []struct {
		name    string
		handler gin.HandlerFunc
	}{
		{"CreateRepostHandler", CreateRepostHandler},
		{"DeleteRepostHandler", DeleteRepostHandler},
		{"GetUserRepostsHandler", GetUserRepostsHandler},
	}

	for _, tc := range handlers {
		t.Run(tc.name+"_MissingUserID", func(t *testing.T) {
			w := executeHandler(t, tc.handler, nil, `{"post_id":1,"user_id":1}`)
			assertErrorContract(t, w, http.StatusUnauthorized, numan_error.CodeUserIsNotIdentified)
		})

		t.Run(tc.name+"_InvalidUserIDType", func(t *testing.T) {
			w := executeHandler(t, tc.handler, struct{}{}, `{"post_id":1,"user_id":1}`)
			assertErrorContract(t, w, http.StatusUnauthorized, numan_error.CodeUnauthorized)
		})

		t.Run(tc.name+"_MalformedJSON", func(t *testing.T) {
			w := executeHandler(t, tc.handler, int64(42), `{invalid-json`)
			assertErrorContract(t, w, http.StatusBadRequest, numan_error.CodeInvalidPayload)
		})

		t.Run(tc.name+"_InvalidZeroID", func(t *testing.T) {
			w := executeHandler(t, tc.handler, int64(42), `{"post_id":0,"user_id":0}`)
			assertErrorContract(t, w, http.StatusBadRequest, numan_error.CodeInvalidPayload)
		})
	}
}
