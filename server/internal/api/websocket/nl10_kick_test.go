package websocket

import (
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForceDisconnectUser_EvictsClientAndCommunities(t *testing.T) {
	_ = test.SetupTestRedis(t)

	InitHub()
	t.Cleanup(func() {
		Shutdown()
	})

	globalHubMu.RLock()
	h := globalHub
	globalHubMu.RUnlock()
	require.NotNil(t, h)

	const uid int64 = 987654
	const commID int64 = 555

	c1 := &client{
		Hub:      h,
		UserID:   uid,
		DeviceID: "dev-1",
		Send:     make(chan []byte, 4),
	}
	c2 := &client{
		Hub:      h,
		UserID:   uid,
		DeviceID: "dev-2",
		Send:     make(chan []byte, 4),
	}

	h.Register <- c1
	h.Register <- c2
	h.SubscribeCommunity <- communitySubscription{Client: c1, CommunityID: commID}
	h.SubscribeCommunity <- communitySubscription{Client: c2, CommunityID: commID}

	require.Eventually(t, func() bool {
		return h.activeConns.Load() == 2
	}, time.Second, 10*time.Millisecond)

	kicked := ForceDisconnectUser(uid)
	assert.Equal(t, 2, kicked, "both active connections of blocked user must be disconnected")
	assert.Equal(t, int64(0), h.activeConns.Load())
	assert.Equal(t, int64(0), h.activeUsers.Load())

	// Channels must be closed immediately so writePump exits and drops the socket.
	_, open1 := <-c1.Send
	_, open2 := <-c2.Send
	assert.False(t, open1, "c1.Send must be closed after ForceDisconnectUser")
	assert.False(t, open2, "c2.Send must be closed after ForceDisconnectUser")

	// Second kick is idempotent (0 remaining).
	assert.Equal(t, 0, ForceDisconnectUser(uid))
}
