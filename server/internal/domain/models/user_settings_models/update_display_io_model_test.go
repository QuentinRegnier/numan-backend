package user_settings_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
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
