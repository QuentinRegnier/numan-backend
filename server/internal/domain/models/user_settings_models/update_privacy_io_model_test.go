package user_settings_models_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatePrivacyInput_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	var nilIn *user_settings_models.UpdatePrivacyInput
	assertBadRequest(t, nilIn.Validate())
	require.NoError(t, (&user_settings_models.UpdatePrivacyInput{
		ProfileVisibility:      2,
		PostVisibilityDefault:  2,
		ConversationPermission: 3,
		AddGroupPermission:     2,
		AllowTagging:           3,
		AllowMentions:          3,
		HideConnections:        3,
	}).Validate())
	assertBadRequest(t, (&user_settings_models.UpdatePrivacyInput{PostVisibilityDefault: 3}).Validate())
}

func TestUpdatePrivacyInput_GinBindingZeroValues(t *testing.T) {
	gin.SetMode(gin.TestMode)

	bind := func(body string) (user_settings_models.UpdatePrivacyInput, error) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var in user_settings_models.UpdatePrivacyInput
		err := c.ShouldBindJSON(&in)
		return in, err
	}

	in, err := bind(`{
		"profile_visibility":0,
		"post_visibility_default":0,
		"conversation_permission":0,
		"add_group_permission":0,
		"allow_tagging":0,
		"allow_mentions":0,
		"show_online_status":false,
		"send_read_receipts":false,
		"search_by_email_phone":false,
		"show_location":false,
		"hide_connections":0
	}`)
	require.NoError(t, err)
	assert.Equal(t, 0, in.ProfileVisibility)
	assert.False(t, in.ShowOnlineStatus)
	assert.False(t, in.ShowLocation)

	_, err = bind(`{"profile_visibility":9}`)
	require.Error(t, err)
}
