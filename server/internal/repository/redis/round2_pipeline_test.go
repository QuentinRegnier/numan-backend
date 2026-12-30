package redis

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeProfileSelfFastL1_FullAndMissing(t *testing.T) {
	var buf []byte
	appendU32 := func(v uint32) {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], v)
		buf = append(buf, b[:]...)
	}
	appendStr := func(s string) {
		appendU32(uint32(len(s)))
		buf = append(buf, s...)
	}
	appendMiss := func() {
		appendU32(0xFFFFFFFF)
	}

	// 1. UserSettings (present)
	appendStr("settings_blob")
	// 2. UsersAuth (present) + Presence (online=1)
	appendStr("auth_blob")
	appendU32(1)
	// 3. Timeline exists = 1, 2 posts
	appendU32(1)
	appendU32(2)
	// Post 1: id=101, found, reposted=1, 2 comment IDs
	appendStr("101")
	appendStr("post_101_mp")
	appendU32(1)
	appendU32(2)
	appendStr("501")
	appendStr("502")
	// Post 2: id=102, missing, reposted=0, 0 comments
	appendStr("102")
	appendMiss()
	appendU32(0)
	appendU32(0)
	// 4. Unique comments: 2 (501 found, 502 missing)
	appendU32(2)
	appendStr("501")
	appendStr("comment_501_mp")
	appendStr("502")
	appendMiss()

	var out ProfileSelfFastL1Result
	ok := decodeProfileSelfFastL1(string(buf), &out)
	require.True(t, ok)
	assert.True(t, out.SettingsFound)
	assert.Equal(t, "settings_blob", out.SettingsRaw)
	assert.True(t, out.AuthFound)
	assert.Equal(t, "auth_blob", out.AuthRaw)
	assert.True(t, out.IsOnline)
	assert.True(t, out.TimelineExists)
	assert.False(t, out.AllPostsFound)
	assert.Equal(t, []int64{101, 102}, out.PostIDs)
	assert.Equal(t, []bool{true, false}, out.PostsFound)
	assert.Equal(t, "post_101_mp", out.PostsRaw[0])
	assert.Equal(t, []bool{true, false}, out.RepostedByPost)
	assert.Equal(t, [][]string{{"501", "502"}, nil}, out.CommentRawIDs)
	assert.Equal(t, map[int64]string{501: "comment_501_mp"}, out.CommentsByID)
}

func TestDecodeProfileSelfFastL1_TimelineAbsent(t *testing.T) {
	var buf []byte
	appendU32 := func(v uint32) {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], v)
		buf = append(buf, b[:]...)
	}
	appendU32(0xFFFFFFFF) // settings missing
	appendU32(0xFFFFFFFF) // auth missing
	appendU32(0)          // offline
	appendU32(0)          // timeline absent

	var out ProfileSelfFastL1Result
	ok := decodeProfileSelfFastL1(string(buf), &out)
	require.True(t, ok)
	assert.False(t, out.SettingsFound)
	assert.False(t, out.AuthFound)
	assert.False(t, out.IsOnline)
	assert.False(t, out.TimelineExists)
	assert.Empty(t, out.PostIDs)
}

func TestDecodeProfileSelfFastL1_RejectsTruncated(t *testing.T) {
	var out ProfileSelfFastL1Result
	assert.False(t, decodeProfileSelfFastL1("\x00\x00", &out))
}
