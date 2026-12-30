package redis_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

func TestTelemetryScanAndPatchPostViewMsgPack_RoundTripAllIntWidths(t *testing.T) {
	vec := make([]float32, variables.VectorDimTotal)
	for i := range vec {
		vec[i] = float32(i) * 0.001
	}

	viewTransitions := [][2]int{
		{0, 1},
		{127, 128},       // fixint -> uint8
		{255, 256},       // uint8 -> uint16
		{65535, 65536},   // uint16 -> uint32
		{100000, 100005}, // uint32 -> uint32
	}

	for _, tr := range viewTransitions {
		orig := post_models.PostPayload{
			ID:                50042,
			UserID:            109,
			Content:           "Post complet avec accents éàç et emoji 🚀",
			Hashtags:          []string{"golang", "backend", "perf"},
			IndirectHashtags:  []string{"systems", "redis"},
			Identifiers:       []int64{11, 22, 33},
			MediaIDs:          []int64{901, 902},
			Visibility:        variables.PostVisibilityAll,
			PriorityLevel:     2,
			Location:          "Paris, FR",
			LikeCount:         42,
			CommentCount:      7,
			ViewCount:         tr[0],
			RepostCount:       5,
			ReportCount:       1,
			HasMedia:          true,
			IAScoreMax:        0.125,
			Vector:            vec,
			VectorVersion:     3,
			Lang:              variables.LangFR,
			TelemetryDwellSum: 12345.5,
			TelemetryDwellSq:  987654.25,
			TelemetryClicks:   9,
			CreatedAt:         1700000000000,
			UpdatedAt:         1700000005000,
		}

		raw, err := msgpack.Marshal(orig)
		require.NoError(t, err)

		meta, ok := repoRedis.ScanTelemetryPostMeta(raw)
		require.True(t, ok, "ScanTelemetryPostMeta must succeed for transition %v", tr)
		assert.Equal(t, orig.ID, meta.ID)
		assert.Equal(t, orig.UserID, meta.UserID)
		assert.Equal(t, orig.Visibility, meta.Visibility)
		assert.Equal(t, orig.PriorityLevel, meta.PriorityLevel)
		assert.Equal(t, orig.LikeCount, meta.LikeCount)
		assert.Equal(t, orig.CommentCount, meta.CommentCount)
		assert.Equal(t, orig.ViewCount, meta.ViewCount)
		assert.Equal(t, orig.ReportCount, meta.ReportCount)
		assert.Equal(t, len(orig.MediaIDs), meta.MediaCount)
		assert.Equal(t, orig.Lang, meta.Lang)
		assert.Equal(t, orig.CreatedAt, meta.CreatedAt)
		assert.Equal(t, orig.Hashtags, meta.Hashtags)
		assert.Equal(t, orig.IndirectHashtags, meta.IndirectHashtags)

		patched, patchedOK := repoRedis.AppendPatchedPostViewMsgPack(nil, &meta, tr[1])
		require.True(t, patchedOK)

		var decoded post_models.PostPayload
		require.NoError(t, msgpack.Unmarshal(patched, &decoded))

		expected := orig
		expected.ViewCount = tr[1]
		assert.Equal(t, expected, decoded, "all PostPayload fields must survive in-place view_count patch bit-for-bit")
	}
}

func TestTelemetryBootstrapPhase2AndCommit_FullPipeline(t *testing.T) {
	srv := test.SetupTestRedis(t)
	ctx := context.Background()
	nowMs := domain.NowMillis()
	const callerID int64 = 42

	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, callerID, lite_models.UserLiteRequest{
		ID:         callerID,
		Username:   "alice",
		TrustScore: 0.82,
	}))
	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, 101, lite_models.UserLiteRequest{
		ID:         101,
		Username:   "author101",
		Grade:      1,
		TrustScore: 0.90,
	}))

	vec := make([]float32, variables.VectorDimTotal)
	vec[0] = 0.5
	require.NoError(t, repoRedis.TelemetryProfiles.SetObjectInt64(ctx, callerID, lite_models.TelemetryProfileLite{
		Vector:          vec,
		TopTags:         []string{"go"},
		ConfidenceScore: 0.82,
		TimestampMs:     nowMs - 5000,
		LangWeights:     user_settings_models.DefaultLangWeights(variables.LangFR),
	}))
	require.NoError(t, repoRedis.UserSettings.SetObjectInt64(ctx, callerID, user_settings_models.UserSettingsPayload{
		ID:                 callerID + 1000,
		UserID:             callerID,
		DisplayAndContent:  user_settings_models.DisplayAndContentSettings{Language: variables.LangFR},
		TelemetryVector:    vec,
		TelemetryTimestamp: nowMs - 5000,
	}))
	require.NoError(t, repoRedis.Posts.SetObjectInt64(ctx, 5001, post_models.PostPayload{
		ID:         5001,
		UserID:     101,
		Content:    "Hello",
		Hashtags:   []string{"golng", "active_tag", "fresh_tag"},
		Visibility: variables.PostVisibilityAll,
		ViewCount:  10,
		Lang:       variables.LangFR,
		CreatedAt:  nowMs - 1000,
	}))

	// Seed HashtagCanon & active tag
	require.NoError(t, repoRedis.HashtagCanon.HSet(ctx, variables.HashtagCanonSubKey(variables.LangFR), "golng", "golang"))
	require.NoError(t, repoRedis.Tags.SAdd(ctx, variables.ActiveTagsSubKey(variables.LangFR), "active_tag"))

	// RTT #1 : Bootstrap
	boot := repoRedis.FetchTelemetrySyncBootstrap(ctx, callerID, float64(nowMs+1200000), []int64{5001, 9999})
	require.NoError(t, boot.FeedScheduleErr)
	require.True(t, boot.UserLiteFound)
	require.True(t, boot.ProfileFound)
	require.True(t, boot.SettingsFound)
	require.Len(t, boot.PostsRawByIdx, 2)
	require.NotEmpty(t, boot.PostsRawByIdx[0])
	assert.Empty(t, boot.PostsRawByIdx[1])

	meta, ok := repoRedis.ScanTelemetryPostMeta(boot.PostsRawByIdx[0])
	require.True(t, ok)
	patchedBytes, ok := repoRedis.AppendPatchedPostViewMsgPack(nil, &meta, 11)
	require.True(t, ok)

	// RTT #2 : Phase 2
	tagReqs := []repoRedis.TagLookupRequest{
		{Lang: variables.LangFR, CleanTag: "golng"},
		{Lang: variables.LangFR, CleanTag: "active_tag"},
		{Lang: variables.LangFR, CleanTag: "fresh_tag"},
	}
	p2 := repoRedis.ExecuteTelemetryPhase2(ctx, repoRedis.TelemetryPhase2Request{
		UpdatedPosts:   []repoRedis.EncodedInt64Item{{ID: 5001, Data: patchedBytes}},
		UpdatedPostIDs: []int64{5001},
		CallerID:       callerID,
		AuthorIDs:      []int64{101},
		WindowItems: []repoRedis.ZWindowTrackAndCountItem{
			{ID: 101, CutoffMs: nowMs - 86400000, CreatedMs: nowMs - 1000, Member: "5001", TTL: variables.AuthorPostWindowTTL},
			{ID: 101, CutoffMs: nowMs - 86400000, CreatedMs: nowMs - 500, Member: "5002", TTL: variables.AuthorPostWindowTTL},
		},
		WindowCutoffMs: nowMs - 86400000,
		TagLookups:     tagReqs,
	})
	require.NoError(t, p2.PostsWriteErr)
	require.True(t, p2.AuthorsLoaded)
	assert.Equal(t, int64(101), p2.AuthorsByID[101].ID)
	assert.Equal(t, []int64{1, 2}, p2.WindowCounts)
	require.Len(t, p2.TagResults, 3)
	assert.Equal(t, "golang", p2.TagResults[0].CanonLang)
	assert.True(t, p2.TagResults[1].IsActive)
	assert.False(t, p2.TagResults[2].IsActive)

	// Verify post ViewCount updated in L1
	var reloadedPost post_models.PostPayload
	require.NoError(t, repoRedis.Posts.GetObjectInt64(ctx, 5001, &reloadedPost))
	assert.Equal(t, 11, reloadedPost.ViewCount)

	// RTT #3 : Commit (verify exact JSON contract on TelemetryEvent enqueue + tag promotion + ZSET ranking)
	repostID := int64(777)
	ev := telemetry_models.TelemetryEvent{
		PostID:       5001,
		DwellTimeMs:  2500,
		IsClicked:    true,
		DeepScroll:   false,
		ProfileVisit: true,
		ViaRepostID:  &repostID,
	}
	commit := repoRedis.ExecuteTelemetryCommit(ctx, repoRedis.TelemetryCommitRequest{
		CallerID:    callerID,
		SaveProfile: true,
		Profile: lite_models.TelemetryProfileLite{
			Vector:          vec,
			TopTags:         []string{"go"},
			ConfidenceScore: 0.82,
			TimestampMs:     nowMs,
			LangWeights:     user_settings_models.DefaultLangWeights(variables.LangFR),
		},
		PromoteTags: []repoRedis.TagLookupRequest{{Lang: variables.LangFR, CleanTag: "fresh_tag"}},
		RankingOps: []repoRedis.TelemetryZAddItem{
			{
				Collection: repoRedis.RankedPosts,
				SubKey:     variables.StrictRankSubKey(variables.StrictTypeViews, variables.LangFR),
				Score:      11,
				Member:     "5001",
				MaxSize:    variables.MaxStrictElements,
			},
		},
		TelemetryEvents: []telemetry_models.TelemetryEvent{ev},
	})
	require.NoError(t, commit.ProfileErr)
	require.NoError(t, commit.RankingErr)
	require.NoError(t, commit.TelemetryEnqueueErr)

	// Verify fresh_tag promoted in Tags & TagsLex
	isAct, err := repoRedis.Tags.SIsMember(ctx, variables.ActiveTagsSubKey(variables.LangFR), "fresh_tag")
	require.NoError(t, err)
	assert.True(t, isAct)

	// Verify AsyncEvent JSON pushed into queue matches standard json.Marshal contract
	var queuedJSON string
	for s := 0; s < repoRedis.QueueShards; s++ {
		items, _ := srv.LRange(repoRedis.QueueShardKey(s), 0, -1)
		if len(items) > 0 {
			queuedJSON = items[0]
			break
		}
	}
	require.NotEmpty(t, queuedJSON)
	var decodedEv repoRedis.AsyncEvent
	require.NoError(t, json.Unmarshal([]byte(queuedJSON), &decodedEv))
	assert.Equal(t, int64(5001), decodedEv.ID)
	assert.Equal(t, repoRedis.EntityTelemetry, decodedEv.Type)
	assert.Equal(t, repoRedis.ActionCreate, decodedEv.Action)
	assert.Equal(t, repoRedis.TargetAll, decodedEv.Targets)
	payloadMap, ok := decodedEv.Payload.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(5001), payloadMap["post_id"])
	assert.Equal(t, float64(2500), payloadMap["dwell_time_ms"])
	assert.Equal(t, true, payloadMap["is_clicked"])
	assert.Equal(t, false, payloadMap["deep_scroll"])
	assert.Equal(t, true, payloadMap["profile_visit"])
	assert.Equal(t, float64(777), payloadMap["via_repost_id"])
}
