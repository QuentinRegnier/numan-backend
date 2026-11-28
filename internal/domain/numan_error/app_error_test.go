package numan_error

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type customErr struct {
	detail string
}

func (e *customErr) Error() string { return e.detail }

func TestPrimitives_NewErrorfIsAsJoinUnwrap(t *testing.T) {
	sentinel := New("sentinel failure")
	require.EqualError(t, sentinel, "sentinel failure")

	wrapped := Errorf("context layer: %w", sentinel)
	assert.True(t, Is(wrapped, sentinel))
	assert.Equal(t, sentinel, Unwrap(wrapped))

	custom := &customErr{detail: "custom detail"}
	wrappedCustom := Errorf("outer: %w", custom)
	var target *customErr
	require.True(t, As(wrappedCustom, &target))
	assert.Equal(t, "custom detail", target.detail)

	joined := Join(sentinel, custom)
	assert.True(t, Is(joined, sentinel))
	var joinedTarget *customErr
	require.True(t, As(joined, &joinedTarget))
	assert.Equal(t, "custom detail", joinedTarget.detail)
}

func TestAppError_MethodsAndUnwrapChain(t *testing.T) {
	var nilErr *AppError
	assert.Equal(t, "", nilErr.Error())
	assert.Nil(t, nilErr.Unwrap())
	assert.Equal(t, "", nilErr.GetCode())
	assert.Equal(t, 0, nilErr.GetHTTPStatus())

	root := New("sql: connection refused")
	appErr := NewInternal(root)
	assert.Equal(t, http.StatusInternalServerError, appErr.GetHTTPStatus())
	assert.Equal(t, CodeInternalError, appErr.GetCode())
	assert.Equal(t, root, appErr.Unwrap())
	assert.True(t, Is(appErr, root), "exported Unwrap() must allow numan_error.Is to match root cause")
	assert.Contains(t, appErr.Error(), CodeInternalError)
	assert.Contains(t, appErr.Error(), "sql: connection refused")

	withoutCause := NewBadRequest("", "bad input", nil)
	assert.Equal(t, CodeInvalidPayload, withoutCause.GetCode())
	assert.Equal(t, http.StatusBadRequest, withoutCause.GetHTTPStatus())
	assert.Nil(t, withoutCause.Unwrap())
	assert.Equal(t, "[INVALID_PAYLOAD] bad input", withoutCause.Error())
}

func TestAsAppError(t *testing.T) {
	appErr, ok := AsAppError(nil)
	assert.False(t, ok)
	assert.Nil(t, appErr)

	raw := New("raw error")
	appErr, ok = AsAppError(raw)
	assert.False(t, ok)
	assert.Nil(t, appErr)

	direct := NewNotFound(CodeNotFound, "missing", raw)
	appErr, ok = AsAppError(direct)
	require.True(t, ok)
	assert.Same(t, direct, appErr)

	wrapped := Errorf("wrapping: %w", direct)
	appErr, ok = AsAppError(wrapped)
	require.True(t, ok)
	assert.Same(t, direct, appErr)

	var typedNil *AppError
	appErr, ok = AsAppError(typedNil)
	assert.False(t, ok)
	assert.Nil(t, appErr)
}

func TestSemanticConstructors(t *testing.T) {
	cause := New("root cause")

	intNoArg := NewInternal()
	assert.Equal(t, http.StatusInternalServerError, intNoArg.HTTPStatus)
	assert.Equal(t, CodeInternalError, intNoArg.Code)
	assert.Nil(t, intNoArg.Err)

	intWithCause := NewInternal(cause)
	assert.Equal(t, cause, intWithCause.Err)

	nfDefault := NewNotFound("", "not found", cause)
	assert.Equal(t, http.StatusNotFound, nfDefault.HTTPStatus)
	assert.Equal(t, CodeNotFound, nfDefault.Code)
	assert.Equal(t, cause, nfDefault.Err)

	nfCustom := NewNotFound(CodeMissingFile, "missing file", nil)
	assert.Equal(t, CodeMissingFile, nfCustom.Code)

	forbDefault := NewForbidden("", "forbidden", cause)
	assert.Equal(t, http.StatusForbidden, forbDefault.HTTPStatus)
	assert.Equal(t, CodeForbidden, forbDefault.Code)

	forbCustom := NewForbidden(CodeUserBanned, "banned", nil)
	assert.Equal(t, CodeUserBanned, forbCustom.Code)

	badDefault := NewBadRequest("", "bad", cause)
	assert.Equal(t, http.StatusBadRequest, badDefault.HTTPStatus)
	assert.Equal(t, CodeInvalidPayload, badDefault.Code)

	confDefault := NewConflict("", "conflict", cause)
	assert.Equal(t, http.StatusConflict, confDefault.HTTPStatus)
	assert.Equal(t, CodeConflict, confDefault.Code)

	unauthDefault := NewUnauthorized("", "unauth", cause)
	assert.Equal(t, http.StatusUnauthorized, unauthDefault.HTTPStatus)
	assert.Equal(t, CodeUnauthorized, unauthDefault.Code)

	tmr := NewTooManyRequests("slow down", cause)
	assert.Equal(t, http.StatusTooManyRequests, tmr.HTTPStatus)
	assert.Equal(t, CodeTooManyRequests, tmr.Code)

	custom := NewAppError(http.StatusServiceUnavailable, CodeServiceUnavailable, "unavailable", cause)
	assert.Equal(t, http.StatusServiceUnavailable, custom.HTTPStatus)
	assert.Equal(t, CodeServiceUnavailable, custom.Code)
	assert.Equal(t, "unavailable", custom.Message)
	assert.Equal(t, cause, custom.Err)
}

func TestCombine(t *testing.T) {
	e1 := NewBadRequest(CodeInvalidPayload, "invalid title", New("bad title"))
	e2 := NewInternal(New("db down"))

	assert.Same(t, e2, Combine(nil, e2))
	assert.Same(t, e1, Combine(e1, nil))
	assert.Nil(t, Combine(nil, nil))

	combined := Combine(e1, e2)
	require.NotNil(t, combined)
	assert.Equal(t, http.StatusInternalServerError, combined.HTTPStatus)
	assert.Equal(t, "INVALID_PAYLOAD_AND_INTERNAL_SERVER_ERROR", combined.Code)
	assert.Equal(t, "invalid title | "+e2.Message, combined.Message)
	assert.True(t, Is(combined, e1.Err))
	assert.True(t, Is(combined, e2.Err))
}
