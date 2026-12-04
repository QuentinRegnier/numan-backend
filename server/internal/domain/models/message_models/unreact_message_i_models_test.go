package message_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnreactMessageInput_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}
	var nilIn *message_models.UnreactMessageInput
	assertBadRequest(t, nilIn.Validate())

	assertBadRequest(t, (&message_models.UnreactMessageInput{MessageID: 0}).Validate())
	assertBadRequest(t, (&message_models.UnreactMessageInput{MessageID: -1}).Validate())
	require.NoError(t, (&message_models.UnreactMessageInput{MessageID: 1}).Validate())
}
