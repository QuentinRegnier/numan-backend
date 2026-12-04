package two_factor_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertBadRequestDeletePasskey(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestDeletePasskeyInput_Validate(t *testing.T) {
	var nilDel *two_factor_models.DeletePasskeyInput
	assertBadRequestDeletePasskey(t, nilDel.Validate())

	require.NoError(t, (&two_factor_models.DeletePasskeyInput{PasskeyID: 1}).Validate())
	assertBadRequestDeletePasskey(t, (&two_factor_models.DeletePasskeyInput{PasskeyID: 0}).Validate())
	assertBadRequestDeletePasskey(t, (&two_factor_models.DeletePasskeyInput{PasskeyID: -5}).Validate())
}
