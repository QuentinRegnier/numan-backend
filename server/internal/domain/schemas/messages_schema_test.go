package schemas

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMessagesSchema_VisibilityAndTimestamps(t *testing.T) {
	assert.Equal(t, reflect.Bool, MessagesSchema["visibility"], "messaging.messages schema must declare boolean visibility")
	assert.Equal(t, reflect.Int64, MessagesSchema["created_at"], "messaging.messages schema must declare int64 epoch-ms created_at")
	assert.Equal(t, reflect.Int64, MessagesSchema["updated_at"], "messaging.messages schema must declare int64 epoch-ms updated_at")
}
