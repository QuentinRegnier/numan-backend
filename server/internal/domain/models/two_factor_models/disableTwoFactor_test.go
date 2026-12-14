package two_factor_models_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertBadRequestDisableTwoFactor(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestDisableTwoFactorInput_Validate(t *testing.T) {
	var nilDis *two_factor_models.DisableTwoFactorInput
	assertBadRequestDisableTwoFactor(t, nilDis.Validate())

	require.NoError(t, (&two_factor_models.DisableTwoFactorInput{PasswordHash: "hash", Method: variables.TwoFactorMethodNone}).Validate())
	require.NoError(t, (&two_factor_models.DisableTwoFactorInput{PasswordHash: "hash", Method: variables.TwoFactorMethodEmail}).Validate())
	require.NoError(t, (&two_factor_models.DisableTwoFactorInput{PasswordHash: "hash", Method: variables.TwoFactorMethodTOTP}).Validate())
	require.NoError(t, (&two_factor_models.DisableTwoFactorInput{PasswordHash: "hash", Method: variables.TwoFactorMethodPasskey}).Validate())

	assertBadRequestDisableTwoFactor(t, (&two_factor_models.DisableTwoFactorInput{PasswordHash: "  ", Method: 1}).Validate())
	assertBadRequestDisableTwoFactor(t, (&two_factor_models.DisableTwoFactorInput{PasswordHash: "hash", Method: 4}).Validate())
	assertBadRequestDisableTwoFactor(t, (&two_factor_models.DisableTwoFactorInput{PasswordHash: "hash", Method: -1}).Validate())
}

func TestDisableTwoFactorInput_GinBindingZeroMethod(t *testing.T) {
	gin.SetMode(gin.TestMode)

	bind := func(body string) (two_factor_models.DisableTwoFactorInput, error) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var in two_factor_models.DisableTwoFactorInput
		err := c.ShouldBindJSON(&in)
		return in, err
	}

	in, err := bind(`{"password_hash":"hash","method":0}`)
	require.NoError(t, err)
	assert.Equal(t, 0, in.Method)

	_, err = bind(`{"password_hash":"hash","method":9}`)
	require.Error(t, err)
}
