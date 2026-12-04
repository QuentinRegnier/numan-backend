package moderation_models_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestTicketInfoInput_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	assertBadRequest(t, (*moderation_models.RequestTicketInfoInput)(nil).Validate())
	assertBadRequest(t, (&moderation_models.RequestTicketInfoInput{ReportID: 0, Question: "Précisions ?"}).Validate())
	assertBadRequest(t, (&moderation_models.RequestTicketInfoInput{ReportID: 1, Question: "  "}).Validate())
	assertBadRequest(t, (&moderation_models.RequestTicketInfoInput{ReportID: 1, Question: strings.Repeat("q", 1001)}).Validate())
	assert.NoError(t, (&moderation_models.RequestTicketInfoInput{ReportID: 1, Question: "Précisions ?"}).Validate())
}
