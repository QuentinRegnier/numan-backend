package pkg

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateToken(t *testing.T) {
	t.Run("returns AppError when JWT_SECRET is missing", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "")
		tok, err := GenerateToken(42, "dev-1", 60)
		assert.Empty(t, tok)
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	})

	t.Run("generates signed JWT when JWT_SECRET is configured", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "unit-test-secret-key")
		tok, err := GenerateToken(42, "dev-1", 60)
		require.NoError(t, err)
		assert.NotEmpty(t, tok)
	})
}

func TestToMap(t *testing.T) {
	type sample struct {
		ID      int64  `bson:"id"`
		Name    string `json:"name,omitempty"`
		Ignored string `bson:"-"`
		NoTag   string
	}

	t.Run("converts struct and pointer to map", func(t *testing.T) {
		in := sample{ID: 99, Name: "alice", Ignored: "secret", NoTag: "skip"}
		m, err := ToMap(in)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"id": int64(99), "name": "alice"}, m)

		mPtr, err := ToMap(&in)
		require.NoError(t, err)
		assert.Equal(t, m, mPtr)
	})

	t.Run("returns AppError on non-struct input", func(t *testing.T) {
		m, err := ToMap(123)
		assert.Nil(t, m)
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
		require.Error(t, appErr.Unwrap())
		assert.Contains(t, appErr.Unwrap().Error(), "int")
	})
}

func TestGetUserIDFromContext(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("returns 401 when userID missing", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		id, err := GetUserIDFromContext(c)
		assert.Zero(t, id)
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, appErr.Code)
	})

	t.Run("parses int64, string, float64, and int", func(t *testing.T) {
		cases := []struct {
			name string
			val  any
			want int64
		}{
			{name: "int64", val: int64(101), want: 101},
			{name: "string", val: "202", want: 202},
			{name: "float64", val: float64(303), want: 303},
			{name: "int", val: 404, want: 404},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Set("userID", tc.val)
				got, err := GetUserIDFromContext(c)
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			})
		}
	})

	t.Run("returns 400 on malformed string userID", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Set("userID", "not-a-number")
		id, err := GetUserIDFromContext(c)
		assert.Zero(t, id)
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	})

	t.Run("returns 401 on unexpected userID type", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Set("userID", true)
		id, err := GetUserIDFromContext(c)
		assert.Zero(t, id)
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeUnauthorized, appErr.Code)
		require.Error(t, appErr.Unwrap())
		assert.Contains(t, appErr.Unwrap().Error(), "bool")
	})
}

func TestValidateStructAndHelpers(t *testing.T) {
	type payload struct {
		Name string `binding:"required"`
	}
	require.NoError(t, ValidateStruct(payload{Name: "numan"}))
	require.Error(t, ValidateStruct(payload{}))

	assert.Equal(t, "&lt;script&gt;hi&lt;/script&gt;", CleanStr("  <script>hi</script>  "))
	assert.Equal(t, []int64{10, 20}, ExtractMentions("hello @{10} and @{20} and @{10}"))
}
