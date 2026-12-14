package user_settings_models_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateDisplayInput_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	var nilIn *user_settings_models.UpdateDisplayInput
	assertBadRequest(t, nilIn.Validate())
	require.NoError(t, (&user_settings_models.UpdateDisplayInput{Theme: 2, Language: 0, SafeForCommute: true}).Validate())
	assertBadRequest(t, (&user_settings_models.UpdateDisplayInput{Theme: 3}).Validate())
	assertBadRequest(t, (&user_settings_models.UpdateDisplayInput{Language: -2}).Validate())
}

func TestUpdateDisplayInput_GinBindingZeroValues(t *testing.T) {
	gin.SetMode(gin.TestMode)

	bind := func(body string) (user_settings_models.UpdateDisplayInput, error) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var in user_settings_models.UpdateDisplayInput
		err := c.ShouldBindJSON(&in)
		return in, err
	}

	in, err := bind(`{"theme":0,"language":0,"safe_for_commute":false}`)
	require.NoError(t, err)
	assert.Equal(t, 0, in.Theme)
	assert.Equal(t, 0, in.Language)
	assert.False(t, in.SafeForCommute)

	_, err = bind(`{"theme":99,"language":0,"safe_for_commute":false}`)
	require.Error(t, err)
}
