package jsoncodec_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type samplePayload struct {
	Name  string `json:"name" binding:"required"`
	Count int    `json:"count" binding:"min=1"`
}

func TestBindJSON_Valid(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{"name":"numan","count":3}`))
	c.Request.Header.Set("Content-Type", "application/json")

	var dst samplePayload
	require.NoError(t, jsoncodec.BindJSON(c, &dst))
	assert.Equal(t, "numan", dst.Name)
	assert.Equal(t, 3, dst.Count)
}

func TestBindJSON_Errors(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("nil_request", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		var dst samplePayload
		require.Error(t, jsoncodec.BindJSON(c, &dst))
	})

	t.Run("malformed_json", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{bad`))
		var dst samplePayload
		require.Error(t, jsoncodec.BindJSON(c, &dst))
	})

	t.Run("validation_failure", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{"count":0}`))
		var dst samplePayload
		require.Error(t, jsoncodec.BindJSON(c, &dst))
	})
}

func TestWriteJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("success", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		jsoncodec.WriteJSON(c, http.StatusCreated, samplePayload{Name: "ok", Count: 2})
		assert.Equal(t, http.StatusCreated, w.Code)
		assert.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
		assert.JSONEq(t, `{"name":"ok","count":2}`, w.Body.String())
	})

	t.Run("marshal_error_returns_500", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		jsoncodec.WriteJSON(c, http.StatusOK, make(chan int))
		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})
}
