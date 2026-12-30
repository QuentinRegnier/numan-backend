package lite_models_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

func TestMemberSettingsLite_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	var nilSettings *lite_models.MemberSettingsLite
	assertBadRequest(t, nilSettings.Validate())

	require.NoError(t, (&lite_models.MemberSettingsLite{Pinned: -1, MuteExpireAt: -1}).Validate())
	assertBadRequest(t, (&lite_models.MemberSettingsLite{IsMuted: -1}).Validate())
	assertBadRequest(t, (&lite_models.MemberSettingsLite{IsMuted: 3}).Validate())
	assertBadRequest(t, (&lite_models.MemberSettingsLite{MuteExpireAt: -2}).Validate())
	assertBadRequest(t, (&lite_models.MemberSettingsLite{Pinned: -2}).Validate())
	assertBadRequest(t, (&lite_models.MemberSettingsLite{Pinned: 99}).Validate())
	assertBadRequest(t, (&lite_models.MemberSettingsLite{RestrictedUntil: -1}).Validate())
}

func TestMemberLiteRequest_Validate(t *testing.T) {
	assertBadRequest := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	}

	valid := lite_models.MemberLiteRequest{
		ConversationID: 1,
		UserID:         2,
		Role:           variables.MemberRoleNormal,
		Settings:       lite_models.MemberSettingsLite{Pinned: -1},
	}
	require.NoError(t, valid.Validate())

	var nilMem *lite_models.MemberLiteRequest
	assertBadRequest(t, nilMem.Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 0, UserID: 2}).Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 1, UserID: 0}).Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 1, UserID: 2, Role: 99}).Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 1, UserID: 2, UnreadCount: -1}).Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 1, UserID: 2, FrozenMessageID: -1}).Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 1, UserID: 2, LastReadMessageID: -1}).Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 1, UserID: 2, JoinedAt: -1}).Validate())
	assertBadRequest(t, (&lite_models.MemberLiteRequest{ConversationID: 1, UserID: 2, Settings: lite_models.MemberSettingsLite{Pinned: 99}}).Validate())
}

func TestMemberLiteRequest_FastMsgPackCodecRoundTrip(t *testing.T) {
	cases := []lite_models.MemberLiteRequest{
		{
			ConversationID: 70001,
			UserID:         10001,
			Role:           2,
			Settings: lite_models.MemberSettingsLite{
				IsMuted:           2,
				MuteExpireAt:      -1,
				Pinned:            -1,
				MediaAutoDownload: true,
				RestrictedUntil:   0,
			},
			UnreadCount:       0,
			FrozenMessageID:   0,
			LastReadMessageID: 0,
			JoinedAt:          1700000000000,
		},
		{
			ConversationID: 9223372036854775000,
			UserID:         1900123456789012345,
			Role:           -2,
			Settings: lite_models.MemberSettingsLite{
				IsMuted:           1,
				MuteExpireAt:      1799999999999,
				Pinned:            3,
				MediaAutoDownload: false,
				RestrictedUntil:   1788888888888,
			},
			UnreadCount:       123456,
			FrozenMessageID:   1899999999999999999,
			LastReadMessageID: 1899999999999999998,
			JoinedAt:          1765432109876,
		},
		{
			ConversationID: 1,
			UserID:         2,
			Role:           -4,
			Settings: lite_models.MemberSettingsLite{
				IsMuted:           0,
				MuteExpireAt:      -1,
				Pinned:            0,
				MediaAutoDownload: true,
				RestrictedUntil:   42,
			},
			UnreadCount:       128,
			FrozenMessageID:   32768,
			LastReadMessageID: 65536,
			JoinedAt:          127,
		},
	}

	for _, orig := range cases {
		// 1. Fast encode -> vmihailenco/msgpack Unmarshal
		fastBytes := lite_models.AppendMemberLiteMsgPack(make([]byte, 0, 256), &orig)
		var decodedByStd lite_models.MemberLiteRequest
		require.NoError(t, msgpack.Unmarshal(fastBytes, &decodedByStd))
		assert.Equal(t, orig, decodedByStd)

		// 2. vmihailenco/msgpack Marshal -> Fast decode (bytes & string)
		stdBytes, err := msgpack.Marshal(orig)
		require.NoError(t, err)

		var decodedByFast lite_models.MemberLiteRequest
		require.NoError(t, lite_models.DecodeMemberLiteMsgPack(stdBytes, &decodedByFast))
		assert.Equal(t, orig, decodedByFast)

		var decodedByFastStr lite_models.MemberLiteRequest
		require.NoError(t, lite_models.DecodeMemberLiteMsgPackString(string(stdBytes), &decodedByFastStr))
		assert.Equal(t, orig, decodedByFastStr)

		// 3. Fast encode -> Fast decode
		var fastRoundTrip lite_models.MemberLiteRequest
		require.NoError(t, lite_models.DecodeMemberLiteMsgPack(fastBytes, &fastRoundTrip))
		assert.Equal(t, orig, fastRoundTrip)
	}

	// Verify 0 allocs/op on both encode (into preallocated buffer) and decode.
	sample := cases[1]
	buf := make([]byte, 0, 256)
	encoded := lite_models.AppendMemberLiteMsgPack(buf[:0], &sample)
	var dst lite_models.MemberLiteRequest
	allocsEnc := testing.AllocsPerRun(100, func() {
		buf = lite_models.AppendMemberLiteMsgPack(buf[:0], &sample)
	})
	allocsDec := testing.AllocsPerRun(100, func() {
		_ = lite_models.DecodeMemberLiteMsgPack(encoded, &dst)
	})
	assert.Equal(t, 0.0, allocsEnc)
	assert.Equal(t, 0.0, allocsDec)
}
