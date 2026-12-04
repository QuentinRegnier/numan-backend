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

func TestProposeBlameInput_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	assertBadRequest(t, (*moderation_models.ProposeBlameInput)(nil).Validate())
	assertBadRequest(t, (&moderation_models.ProposeBlameInput{ReportID: 0, Motivation: "Motivation valide"}).Validate())
	assertBadRequest(t, (&moderation_models.ProposeBlameInput{ReportID: 1, Motivation: "  no  "}).Validate())
	assertBadRequest(t, (&moderation_models.ProposeBlameInput{ReportID: 1, Motivation: strings.Repeat("m", 1001)}).Validate())
	assert.NoError(t, (&moderation_models.ProposeBlameInput{ReportID: 1, Motivation: "Infraction caractérisée"}).Validate())
}
