package relation_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelationActionInput_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	var nilIn *relation_models.RelationActionInput
	assertBadRequest(t, nilIn.Validate())
	require.NoError(t, (&relation_models.RelationActionInput{TargetID: 10, Action: true}).Validate())
	require.NoError(t, (&relation_models.RelationActionInput{TargetID: 10, Action: false}).Validate())
	assertBadRequest(t, (&relation_models.RelationActionInput{TargetID: 0, Action: true}).Validate())
	assertBadRequest(t, (&relation_models.RelationActionInput{TargetID: -5, Action: false}).Validate())
}
