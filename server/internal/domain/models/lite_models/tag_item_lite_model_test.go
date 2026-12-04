package lite_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTagPostItem_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	require.NoError(t, (&lite_models.TagPostItem{PostID: 10}).Validate())
	var nilTag *lite_models.TagPostItem
	assertBadRequest(t, nilTag.Validate())
	assertBadRequest(t, (&lite_models.TagPostItem{PostID: 0}).Validate())
	assertBadRequest(t, (&lite_models.TagPostItem{PostID: -1}).Validate())
}
