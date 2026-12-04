package saved_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavedPayload_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	var nilP *saved_models.SavedPayload
	assertBadRequest(t, nilP.Validate())

	valid := saved_models.SavedPayload{
		ID:        1,
		UserID:    2,
		PostID:    3,
		CreatedAt: 1700000000000,
	}
	require.NoError(t, valid.Validate())

	bad := valid
	bad.ID = 0
	assertBadRequest(t, bad.Validate())

	bad = valid
	bad.UserID = -1
	assertBadRequest(t, bad.Validate())

	bad = valid
	bad.PostID = 0
	assertBadRequest(t, bad.Validate())

	bad = valid
	bad.CreatedAt = -1
	assertBadRequest(t, bad.Validate())
}
