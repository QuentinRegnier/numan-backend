package security_service_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertAppErrorNotDoubleWrapped(t *testing.T, err error, expectedStatus int, expectedCode string) {
	t.Helper()
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok, "expected *numan_error.AppError, got %T", err)
	assert.Equal(t, expectedStatus, appErr.HTTPStatus)
	assert.Equal(t, expectedCode, appErr.Code)
	if appErr.Unwrap() != nil {
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(t, innerIsAppErr, "AppError must never double-wrap another AppError: %v", innerAppErr)
	}
}

func TestLeftAdmin(t *testing.T) {
	ctx := context.Background()

	t.Run("invalid callerID returns 401", func(t *testing.T) {
		test.SetupTestRedis(t)
		err := security_service.LeftAdmin(ctx, 0)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusUnauthorized, numan_error.CodeUnauthorized)
	})

	t.Run("L1 speed cache hit checks admin grade", func(t *testing.T) {
		test.SetupTestRedis(t)

		normalUser := auth_models.UserPayload{ID: 101, Username: "alice", Grade: 0}
		require.NoError(t, cache_service.AddUserToSpeedCache(ctx, normalUser, user_settings_models.UserSettingsPayload{}))
		assertAppErrorNotDoubleWrapped(t, security_service.LeftAdmin(ctx, 101), http.StatusForbidden, numan_error.CodeForbidden)

		adminUser := auth_models.UserPayload{ID: 102, Username: "admin", Grade: variables.UserGradeAdmin}
		require.NoError(t, cache_service.AddUserToSpeedCache(ctx, adminUser, user_settings_models.UserSettingsPayload{}))
		require.NoError(t, security_service.LeftAdmin(ctx, 102))
	})

	t.Run("L3 database error propagates without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("simulated pg failure")
		}, nil)

		err := security_service.LeftAdmin(ctx, 200)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("L3 fallback handles not found, banned, and valid admin", func(t *testing.T) {
		test.SetupTestRedis(t)
		now := domain.NowTime()

		// Not found
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		assertAppErrorNotDoubleWrapped(t, security_service.LeftAdmin(ctx, 201), http.StatusNotFound, numan_error.CodeNotFound)

		userCols := []string{
			"id", "username", "email", "email_verified", "phone", "phone_verified",
			"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
			"profile_picture_id", "grade", "location", "school", "work", "badges",
			"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
			"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
		}

		// Non-admin from L3 -> 403
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(userCols, [][]driver.Value{{
				int64(204), "regularuser", "r@numan.app", true, "+33600000003", true,
				"hash", "Reg", "User", "2000-01-01T00:00:00Z", int64(1), "Bio",
				nil, int64(0), "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				false, int64(0), nil, 0.9, int64(0),
			}}), nil
		}, nil)
		assertAppErrorNotDoubleWrapped(t, security_service.LeftAdmin(ctx, 204), http.StatusForbidden, numan_error.CodeForbidden)

		// Banned admin on L3 fallback (after GetUserLite fails) -> 403
		calls := 0
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			calls++
			if calls == 1 {
				return nil, numan_error.New("transient error during GetUserLite")
			}
			return test.NewMockRows(userCols, [][]driver.Value{{
				int64(202), "bannedadmin", "b@numan.app", true, "+33600000001", true,
				"hash", "Ban", "Admin", "2000-01-01T00:00:00Z", int64(1), "Bio",
				nil, int64(variables.UserGradeAdmin), "Paris", nil, nil, "{}",
				false, true, "abuse", nil, now, now,
				false, int64(0), nil, 0.0, int64(0),
			}}), nil
		}, nil)
		assertAppErrorNotDoubleWrapped(t, security_service.LeftAdmin(ctx, 202), http.StatusForbidden, numan_error.CodeForbidden)

		// Active admin -> nil
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(userCols, [][]driver.Value{{
				int64(203), "superadmin", "a@numan.app", true, "+33600000002", true,
				"hash", "Super", "Admin", "2000-01-01T00:00:00Z", int64(1), "Bio",
				nil, int64(variables.UserGradeAdmin), "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				false, int64(0), nil, 0.9, int64(0),
			}}), nil
		}, nil)
		require.NoError(t, security_service.LeftAdmin(ctx, 203))
	})
}

func TestLeftComment(t *testing.T) {
	ctx := context.Background()

	t.Run("L1 hit enforces ownership and soft-delete stealth", func(t *testing.T) {
		test.SetupTestRedis(t)

		active := comment_models.CommentPayload{ID: 10, PostID: 50, UserID: 7, Content: "hello", Visibility: 1}
		require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, active))

		got, err := security_service.LeftComment(ctx, 10, 7)
		require.NoError(t, err)
		assert.Equal(t, int64(10), got.ID)

		_, err = security_service.LeftComment(ctx, 10, 999)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusForbidden, numan_error.CodeForbidden)

		deleted := comment_models.CommentPayload{ID: 11, PostID: 50, UserID: 7, Content: "gone", Visibility: variables.CommentVisibilitySoftDelete}
		require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, deleted))
		_, err = security_service.LeftComment(ctx, 11, 7)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusNotFound, numan_error.CodeNotFound)
	})

	t.Run("L3 errors propagate without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("pg down")
		}, nil)

		_, err := security_service.LeftComment(ctx, 500, 7)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, sql.ErrNoRows
		}, nil)
		_, err = security_service.LeftComment(ctx, 501, 7)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusNotFound, numan_error.CodeNotFound)
	})
}

func TestLeftConversation(t *testing.T) {
	ctx := context.Background()

	t.Run("L1 hit enforces archived state and admin role", func(t *testing.T) {
		test.SetupTestRedis(t)

		conv := conversation_models.ConversationPayload{ID: 30, State: 0}
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))

		adminMember := member_models.MemberPayload{ID: 301, ConversationID: 30, UserID: 1, Role: variables.MemberRoleAdmin}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, adminMember))

		normalMember := member_models.MemberPayload{ID: 302, ConversationID: 30, UserID: 2, Role: variables.MemberRoleNormal}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, normalMember))

		got, err := security_service.LeftConversation(ctx, 30, 1)
		require.NoError(t, err)
		assert.Equal(t, int64(30), got.ID)

		_, err = security_service.LeftConversation(ctx, 30, 2)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusForbidden, numan_error.CodeForbidden)

		archived := conversation_models.ConversationPayload{ID: 31, State: variables.ConversationStateArchived}
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, archived))
		archivedAdmin := member_models.MemberPayload{ID: 303, ConversationID: 31, UserID: 1, Role: variables.MemberRoleAdmin}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, archivedAdmin))

		_, err = security_service.LeftConversation(ctx, 31, 1)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusNotFound, numan_error.CodeNotFound)
	})

	t.Run("L3 error propagates without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("pg down")
		}, nil)

		_, err := security_service.LeftConversation(ctx, 999, 1)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("L3 parallel fallback hydrates conversation and member in L1", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_get_conversation_json") {
				return test.NewMockRows(
					[]string{"func_get_conversation_json"},
					[][]driver.Value{{[]byte(`{"id":32,"type":3,"title":"Hydrated L3","state":0}`)}},
				), nil
			}
			if strings.Contains(query, "func_get_member") {
				return test.NewMockRows(
					[]string{"id", "conversation_id", "user_id", "role", "settings", "joined_at", "unread_count", "frozen_message_id", "last_read_message_id", "created_at", "updated_at"},
					[][]driver.Value{{int64(3201), int64(32), int64(7), int64(variables.MemberRoleOwner), `{}`, int64(1000), int64(0), nil, nil, int64(1000), int64(1000)}},
				), nil
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		got, err := security_service.LeftConversation(ctx, 32, 7)
		require.NoError(t, err)
		assert.Equal(t, int64(32), got.ID)
		assert.Equal(t, "Hydrated L3", got.Title)

		cachedConv, errConv := object_cache_service.GetConversationFromObjectCache(ctx, 32)
		require.NoError(t, errConv)
		assert.Equal(t, "Hydrated L3", cachedConv.Title)

		cachedMem, errMem := object_cache_service.GetMemberFromObjectCache(ctx, 32, 7)
		require.NoError(t, errMem)
		assert.Equal(t, variables.MemberRoleOwner, cachedMem.Role)
	})
}

func TestLeftMember(t *testing.T) {
	ctx := context.Background()

	t.Run("L1 hit validates participation role", func(t *testing.T) {
		test.SetupTestRedis(t)

		active := member_models.MemberPayload{ID: 401, ConversationID: 40, UserID: 10, Role: variables.MemberRoleNormal}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, active))

		got, err := security_service.LeftMember(ctx, 40, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(401), got.ID)

		banned := member_models.MemberPayload{ID: 402, ConversationID: 40, UserID: 11, Role: -2}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, banned))

		_, err = security_service.LeftMember(ctx, 40, 11)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusForbidden, numan_error.CodeForbidden)
	})

	t.Run("L3 error propagates without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("pg down")
		}, nil)

		_, err := security_service.LeftMember(ctx, 40, 999)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})
}

func TestLeftMessage(t *testing.T) {
	ctx := context.Background()

	t.Run("L1 hit enforces visibility and sender ownership", func(t *testing.T) {
		test.SetupTestRedis(t)

		visible := message_models.MessagePayload{ID: 501, ConversationID: 40, SenderID: 10, Visibility: true}
		require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, visible))

		got, err := security_service.LeftMessage(ctx, 501, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(501), got.ID)

		_, err = security_service.LeftMessage(ctx, 501, 99)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusForbidden, numan_error.CodeForbidden)

		hidden := message_models.MessagePayload{ID: 502, ConversationID: 40, SenderID: 10, Visibility: false}
		require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, hidden))

		_, err = security_service.LeftMessage(ctx, 502, 10)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusNotFound, numan_error.CodeNotFound)
	})

	t.Run("L3 error propagates without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("pg down")
		}, nil)

		_, err := security_service.LeftMessage(ctx, 999, 10)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})
}

func TestLeftPost(t *testing.T) {
	ctx := context.Background()

	t.Run("L1 hit enforces author ownership", func(t *testing.T) {
		test.SetupTestRedis(t)

		post := post_models.PostPayload{ID: 601, UserID: 15}
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))

		got, err := security_service.LeftPost(ctx, 601, 15)
		require.NoError(t, err)
		assert.Equal(t, int64(601), got.ID)

		_, err = security_service.LeftPost(ctx, 601, 16)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusForbidden, numan_error.CodeForbidden)
	})

	t.Run("L3 error and not found propagate cleanly", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("pg down")
		}, nil)

		_, err := security_service.LeftPost(ctx, 999, 15)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		_, err = security_service.LeftPost(ctx, 998, 15)
		assertAppErrorNotDoubleWrapped(t, err, http.StatusNotFound, numan_error.CodeNotFound)
	})
}
