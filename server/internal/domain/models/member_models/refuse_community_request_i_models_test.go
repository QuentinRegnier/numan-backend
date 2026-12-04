package member_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefuseCommunityRequestInput_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	var nilIn *member_models.RefuseCommunityRequestInput
	assertBadRequest(t, nilIn.Validate())
	assertBadRequest(t, (&member_models.RefuseCommunityRequestInput{ConversationID: 0, TargetUserID: 1}).Validate())
	assertBadRequest(t, (&member_models.RefuseCommunityRequestInput{ConversationID: -1, TargetUserID: 1}).Validate())
	assertBadRequest(t, (&member_models.RefuseCommunityRequestInput{ConversationID: 1, TargetUserID: 0}).Validate())
	assertBadRequest(t, (&member_models.RefuseCommunityRequestInput{ConversationID: 1, TargetUserID: -5}).Validate())
	require.NoError(t, (&member_models.RefuseCommunityRequestInput{ConversationID: 1, TargetUserID: 2}).Validate())
}
