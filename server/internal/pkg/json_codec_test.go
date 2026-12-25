package pkg_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sampleJSONPayload struct {
	Name  string `json:"name" binding:"required"`
	Count int    `json:"count" binding:"min=1"`
}

func TestJSONCodec_MarshalUnmarshal(t *testing.T) {
	in := sampleJSONPayload{Name: "numan", Count: 42}
	raw, err := pkg.Marshal(in)
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"numan","count":42}`, string(raw))

	var out sampleJSONPayload
	require.NoError(t, pkg.Unmarshal(raw, &out))
	assert.Equal(t, in, out)

	indented, err := pkg.MarshalIndent(in, "", "  ")
	require.NoError(t, err)
	assert.Contains(t, string(indented), "\n  \"name\": \"numan\"")
}

func TestJSONCodec_BindJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("valid", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{"name":"numan","count":3}`))
		c.Request.Header.Set("Content-Type", "application/json")

		var dst sampleJSONPayload
		require.NoError(t, pkg.BindJSON(c, &dst))
		assert.Equal(t, "numan", dst.Name)
		assert.Equal(t, 3, dst.Count)
	})

	t.Run("nil_request", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		var dst sampleJSONPayload
		require.Error(t, pkg.BindJSON(c, &dst))
	})

	t.Run("malformed_json", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{bad`))
		var dst sampleJSONPayload
		require.Error(t, pkg.BindJSON(c, &dst))
	})

	t.Run("validation_failure", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{"count":0}`))
		var dst sampleJSONPayload
		require.Error(t, pkg.BindJSON(c, &dst))
	})
}

func TestJSONCodec_WriteJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("success", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		pkg.WriteJSON(c, http.StatusCreated, sampleJSONPayload{Name: "ok", Count: 2})
		assert.Equal(t, http.StatusCreated, w.Code)
		assert.Equal(t, pkg.JSONContentType, w.Header().Get("Content-Type"))
		assert.JSONEq(t, `{"name":"ok","count":2}`, w.Body.String())
	})

	t.Run("marshal_error_returns_500", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		pkg.WriteJSON(c, http.StatusOK, make(chan int))
		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})
}
