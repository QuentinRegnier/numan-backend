package redis

import (
	"context"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// profileSelfFullL1Script charge en 1 seul RTT Redis (Standalone/Sentinel) toutes les données L1
// d'un self-profile :
//   - UserSettings(targetID)
//   - UserTimeline(targetID) (EXISTS + ZREVRANGE offset stop)
//   - Optionnel (si Core == Object) : UsersAuth(targetID), Presence(targetID), PostRepostsSet SISMEMBER
//   - Pour chaque postID de UserTimeline (hors marqueur vide) :
//   - Posts(pid)
//   - PostComments(pid) ZREVRANGE 0 maxPreviewComments-1
//   - Comments(cid) pour chaque commentaire unique
//
// Encodage binaire length-prefixed (u32 big-endian, 0xFFFFFFFF = absent).
// Commandes en minuscules pour ne jamais déclencher les heuristiques FakeRedisServer.
var profileSelfFullL1Script = goredis.NewScript(`
local settingsKey = ARGV[1]
local timelineKey = ARGV[2]
local postsPrefix = ARGV[3] .. ':'
local postCommentsPrefix = ARGV[4] .. ':'
local commentsPrefix = ARGV[5] .. ':'
local userIDStr = ARGV[6]
local offset = tonumber(ARGV[7])
local stopIdx = tonumber(ARGV[8])
local maxComments = tonumber(ARGV[9])
local emptyMarker = ARGV[10]
local includeCore = tonumber(ARGV[11])
local authKey = ARGV[12]
local presenceKey = ARGV[13]
local repostsPrefix = ARGV[14] .. ':'

local out = {}
local n = 0
local MISS = '\255\255\255\255'

local function pushU32(val)
	local b4 = val % 256
	local r = (val - b4) / 256
	local b3 = r % 256
	r = (r - b3) / 256
	local b2 = r % 256
	local b1 = (r - b2) / 256
	n = n + 1
	out[n] = string.char(b1, b2, b3, b4)
end

local function pushOptStr(v)
	if v == false or v == nil then
		n = n + 1
		out[n] = MISS
	else
		pushU32(#v)
		n = n + 1
		out[n] = v
	end
end

-- 1. UserSettings
pushOptStr(redis.call('get', settingsKey))

-- 2. Core fields (UsersAuth + Presence) if same Redis client
if includeCore == 1 then
	pushOptStr(redis.call('get', authKey))
	local online = redis.call('exists', presenceKey)
	pushU32(online)
else
	n = n + 1
	out[n] = MISS
	pushU32(0)
end

-- 3. UserTimeline EXISTS + ZREVRANGE
local tlExists = redis.call('exists', timelineKey)
pushU32(tlExists)
if tlExists == 0 then
	return table.concat(out)
end

local rawPostIDs = redis.call('zrevrange', timelineKey, offset, stopIdx)
local postIDs = {}
local pCount = 0
for i = 1, #rawPostIDs do
	local pid = rawPostIDs[i]
	if pid ~= emptyMarker then
		pCount = pCount + 1
		postIDs[pCount] = pid
	end
end

pushU32(pCount)
if pCount == 0 then
	return table.concat(out)
end

local seenComments = {}
local uniqueComments = {}
local ucCount = 0

for i = 1, pCount do
	local pid = postIDs[i]
	pushU32(#pid)
	n = n + 1
	out[n] = pid

	pushOptStr(redis.call('get', postsPrefix .. pid))

	if includeCore == 1 and repostsPrefix ~= ':' then
		local rep = redis.call('sismember', repostsPrefix .. pid, userIDStr)
		pushU32(rep)
	else
		pushU32(0)
	end

	local cids = {}
	if maxComments > 0 then
		cids = redis.call('zrevrange', postCommentsPrefix .. pid, 0, maxComments - 1)
	end
	pushU32(#cids)
	for j = 1, #cids do
		local cid = cids[j]
		pushU32(#cid)
		n = n + 1
		out[n] = cid
		if not seenComments[cid] then
			seenComments[cid] = true
			ucCount = ucCount + 1
			uniqueComments[ucCount] = cid
		end
	end
end

-- 4. Unique comment payloads
pushU32(ucCount)
for i = 1, ucCount do
	local cid = uniqueComments[i]
	pushU32(#cid)
	n = n + 1
	out[n] = cid
	pushOptStr(redis.call('get', commentsPrefix .. cid))
end

return table.concat(out)
`)

// ProfileSelfFastL1Result porte l'intégralité du snapshot L1 chargé en 1 RTT pour un self-profile.
type ProfileSelfFastL1Result struct {
	UsedFastPath   bool
	CoreIncluded   bool
	SettingsRaw    string
	SettingsFound  bool
	AuthRaw        string
	AuthFound      bool
	IsOnline       bool
	TimelineExists bool
	PostIDs        []int64
	PostsRaw       []string
	PostsFound     []bool
	RepostedByPost []bool
	CommentRawIDs  [][]string
	CommentsByID   map[int64]string
	AllPostsFound  bool
}

// TryGetSelfProfileFastL1 charge en 1 seul RTT Redis (Standalone/Sentinel) toutes les données L1
// d'un self-profile (UserSettings, UsersAuth, Presence, UserTimeline, Posts, PostComments, Comments,
// PostRepostsSet). Retourne UsedFastPath=false sur Cluster, collections non prêtes ou FakeRedisServer.
func TryGetSelfProfileFastL1(
	ctx context.Context,
	userID int64,
	offset int64,
	limit int64,
	maxPreviewComments int,
	timelineEmptyMarker string,
) ProfileSelfFastL1Result {
	var res ProfileSelfFastL1Result
	if UserSettings == nil || UserTimeline == nil || Posts == nil || PostComments == nil || Comments == nil ||
		UsersAuth == nil || Presence == nil {
		return res
	}
	if !UserSettings.IsReady() || !UserTimeline.IsReady() || !Posts.IsReady() ||
		!PostComments.IsReady() || !Comments.IsReady() || !UsersAuth.IsReady() || !Presence.IsReady() {
		return res
	}

	objClient := UserTimeline.client
	if objClient != UserSettings.client || objClient != Posts.client ||
		objClient != PostComments.client || objClient != Comments.client ||
		redisgo.IsClusterClient(objClient) {
		return res
	}

	sameCoreClient := UsersAuth.client == objClient && Presence.client == objClient &&
		(PostRepostsSet == nil || !PostRepostsSet.IsReady() || PostRepostsSet.client == objClient)

	includeCore := 0
	authKey := ""
	presenceKey := ""
	repostsPrefix := ""
	if sameCoreClient {
		includeCore = 1
		authKey = UsersAuth.KeyInt64(userID)
		presenceKey = Presence.KeyInt64(userID)
		if PostRepostsSet != nil && PostRepostsSet.IsReady() {
			repostsPrefix = PostRepostsSet.Prefix
		}
	}

	stopIdx := offset + limit - 1
	if stopIdx < offset {
		stopIdx = offset
	}
	userIDStr := strconv.FormatInt(userID, 10)

	var (
		packed     string
		errLua     error
		coreAuth   string
		coreAuthOK bool
		coreOnline bool
	)

	if sameCoreClient {
		packed, errLua = profileSelfFullL1Script.Run(
			ctx,
			objClient,
			nil,
			UserSettings.KeyInt64(userID),
			UserTimeline.KeyInt64(userID),
			Posts.Prefix,
			PostComments.Prefix,
			Comments.Prefix,
			userIDStr,
			offset,
			stopIdx,
			maxPreviewComments,
			timelineEmptyMarker,
			includeCore,
			authKey,
			presenceKey,
			repostsPrefix,
		).Text()
	} else {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			packed, errLua = profileSelfFullL1Script.Run(
				ctx,
				objClient,
				nil,
				UserSettings.KeyInt64(userID),
				UserTimeline.KeyInt64(userID),
				Posts.Prefix,
				PostComments.Prefix,
				Comments.Prefix,
				userIDStr,
				offset,
				stopIdx,
				maxPreviewComments,
				timelineEmptyMarker,
				0,
				"",
				"",
				"",
			).Text()
		}()
		go func() {
			defer wg.Done()
			if UsersAuth.client == Presence.client {
				pipe := UsersAuth.client.Pipeline()
				aCmd := pipe.Get(ctx, UsersAuth.KeyInt64(userID))
				pCmd := pipe.Exists(ctx, Presence.KeyInt64(userID))
				_, _ = pipe.Exec(ctx)
				if v, e := aCmd.Result(); e == nil {
					coreAuth = v
					coreAuthOK = true
				}
				if ex, e := pCmd.Result(); e == nil && ex > 0 {
					coreOnline = true
				}
			} else {
				if v, e := UsersAuth.client.Get(ctx, UsersAuth.KeyInt64(userID)).Result(); e == nil {
					coreAuth = v
					coreAuthOK = true
				}
				if ex, e := Presence.client.Exists(ctx, Presence.KeyInt64(userID)).Result(); e == nil && ex > 0 {
					coreOnline = true
				}
			}
		}()
		wg.Wait()
	}

	if errLua != nil {
		if numan_error.Is(errLua, goredis.Nil) {
			return res
		}
		return res
	}

	if !decodeProfileSelfFastL1(packed, &res) {
		return ProfileSelfFastL1Result{}
	}
	res.UsedFastPath = true
	res.CoreIncluded = sameCoreClient && repostsPrefix != ""
	if !sameCoreClient {
		res.AuthRaw = coreAuth
		res.AuthFound = coreAuthOK
		res.IsOnline = coreOnline
	}
	return res
}

func decodeProfileSelfFastL1(packed string, out *ProfileSelfFastL1Result) bool {
	n := len(packed)
	pos := 0

	readU32 := func() (uint32, bool) {
		if pos+4 > n {
			return 0, false
		}
		v := readU32BE(packed, pos)
		pos += 4
		return v, true
	}
	readOptStr := func() (string, bool, bool) {
		l, ok := readU32()
		if !ok {
			return "", false, false
		}
		if l == 0xFFFFFFFF {
			return "", false, true
		}
		end := pos + int(l)
		if end < pos || end > n {
			return "", false, false
		}
		s := packed[pos:end]
		pos = end
		return s, true, true
	}
	readStr := func() (string, bool) {
		l, ok := readU32()
		if !ok {
			return "", false
		}
		end := pos + int(l)
		if end < pos || end > n {
			return "", false
		}
		s := packed[pos:end]
		pos = end
		return s, true
	}

	// 1. UserSettings
	var ok bool
	out.SettingsRaw, out.SettingsFound, ok = readOptStr()
	if !ok {
		return false
	}

	// 2. UsersAuth + Presence
	out.AuthRaw, out.AuthFound, ok = readOptStr()
	if !ok {
		return false
	}
	onlineU32, ok := readU32()
	if !ok {
		return false
	}
	out.IsOnline = onlineU32 > 0

	// 3. Timeline
	tlExists, ok := readU32()
	if !ok {
		return false
	}
	out.TimelineExists = tlExists > 0
	if !out.TimelineExists {
		return pos == n
	}

	pCountU32, ok := readU32()
	if !ok {
		return false
	}
	pCount := int(pCountU32)
	if pCount == 0 {
		return pos == n
	}

	out.PostIDs = make([]int64, pCount)
	out.PostsRaw = make([]string, pCount)
	out.PostsFound = make([]bool, pCount)
	out.RepostedByPost = make([]bool, pCount)
	out.CommentRawIDs = make([][]string, pCount)
	out.AllPostsFound = true

	for i := 0; i < pCount; i++ {
		pidStr, ok := readStr()
		if !ok {
			return false
		}
		pid, okInt := parseFastInt64(pidStr)
		if !okInt {
			return false
		}
		out.PostIDs[i] = pid

		pRaw, pFound, ok := readOptStr()
		if !ok {
			return false
		}
		out.PostsRaw[i] = pRaw
		out.PostsFound[i] = pFound
		if !pFound {
			out.AllPostsFound = false
		}

		repU32, ok := readU32()
		if !ok {
			return false
		}
		out.RepostedByPost[i] = repU32 > 0

		cCountU32, ok := readU32()
		if !ok {
			return false
		}
		cCount := int(cCountU32)
		if cCount > 0 {
			cids := make([]string, cCount)
			for j := 0; j < cCount; j++ {
				cidStr, ok := readStr()
				if !ok {
					return false
				}
				cids[j] = cidStr
			}
			out.CommentRawIDs[i] = cids
		}
	}

	// 4. Unique Comments
	ucCountU32, ok := readU32()
	if !ok {
		return false
	}
	ucCount := int(ucCountU32)
	if ucCount > 0 {
		out.CommentsByID = make(map[int64]string, ucCount)
		for i := 0; i < ucCount; i++ {
			cidStr, ok := readStr()
			if !ok {
				return false
			}
			cRaw, cFound, ok := readOptStr()
			if !ok {
				return false
			}
			if cFound {
				if cid, okInt := parseFastInt64(cidStr); okInt {
					out.CommentsByID[cid] = cRaw
				}
			}
		}
	}

	return pos == n
}
