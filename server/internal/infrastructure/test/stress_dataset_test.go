package test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewStressDataset_DeterministicAndCoherent(t *testing.T) {
	cfg := DefaultStressDatasetConfig()
	ds1 := NewStressDataset(cfg)
	ds2 := NewStressDataset(cfg)

	require.Len(t, ds1.Users, cfg.UserCount)
	require.Len(t, ds1.Posts, cfg.PostCount)
	require.Len(t, ds1.HotComments, cfg.HotPostComments)
	require.Len(t, ds1.HotLikes, cfg.HotPostLikes)
	require.Len(t, ds1.Conversations, cfg.ConversationCount)
	require.Len(t, ds1.MegaMembers, cfg.MegaConvMembers)
	require.Len(t, ds1.MegaBanned, cfg.MegaConvBanned)
	require.Len(t, ds1.MegaMuted, cfg.MegaConvMuted)
	require.Len(t, ds1.MegaRequests, cfg.MegaConvRequests)
	require.Len(t, ds1.MegaMessages, cfg.MegaConvMessages)
	require.Len(t, ds1.HotReactions, cfg.HotMsgReactions)
	require.Len(t, ds1.Followers, cfg.RelationCount)
	require.Len(t, ds1.Friends, cfg.RelationCount)
	require.Len(t, ds1.Blocked, cfg.RelationCount)
	require.Len(t, ds1.Notifications, cfg.NotificationCount)
	require.Len(t, ds1.POIs, cfg.POICount)
	require.Len(t, ds1.HotPOIReviews, cfg.HotPOIReviews)
	require.Len(t, ds1.Articles, cfg.ArticleCount)
	require.Len(t, ds1.SyncDeltaIDs, cfg.SyncDeltaCount)

	// Determinism check
	require.Equal(t, ds1.Users[42].Lite.Username, ds2.Users[42].Lite.Username)
	require.Equal(t, ds1.Users[42].Vector224D, ds2.Users[42].Vector224D)
	require.Equal(t, ds1.Posts[10].Content, ds2.Posts[10].Content)
	require.Equal(t, ds1.POIs[10].Latitude, ds2.POIs[10].Latitude)

	// Coherent cross-tier builders
	require.Len(t, ds1.PostMongoDocs(50), 50)
	require.Len(t, ds1.PostPGRows(50), 50)
	require.Len(t, ds1.ConversationMongoDocs(20), 20)
	require.Len(t, ds1.ConversationJSONPGRows(20), 20)
	require.Len(t, ds1.MegaMemberParticipantPGRows(), cfg.MegaConvMembers)
	require.Len(t, ds1.MegaBannedPGRows(), cfg.MegaConvBanned)
}
