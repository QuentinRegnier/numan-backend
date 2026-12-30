package redis

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	json "github.com/goccy/go-json"
	goredis "github.com/redis/go-redis/v9"
)

var totpConsumeAndDelScript = goredis.NewScript(`
if not redis.call('SET', KEYS[1], '1', 'PX', ARGV[1], 'NX') then
	return 0
end
redis.call('DEL', KEYS[2])
return 1
`)

var totpConsumeAndLoginPrefetchScript = goredis.NewScript(`
if not redis.call('SET', KEYS[1], '1', 'PX', ARGV[1], 'NX') then
	return {0}
end
redis.call('DEL', KEYS[2])
local u = false
if ARGV[3] == '1' then
	u = redis.call('GET', KEYS[3])
end
local s = false
if ARGV[4] == '1' then
	local sid = redis.call('GET', KEYS[4])
	if sid then
		s = redis.call('GET', ARGV[2] .. sid)
	end
end
local lite = 0
if ARGV[5] == '1' then
	lite = redis.call('EXISTS', KEYS[5])
end
local tl = -1
local nextIdx = 6
if ARGV[6] == '1' then
	tl = redis.call('EXISTS', KEYS[nextIdx])
	nextIdx = nextIdx + 1
end
local us = false
if ARGV[7] == '1' then
	if lite == 0 then
		us = redis.call('GET', KEYS[nextIdx])
	end
end
return {1, u, s, lite, tl, us}
`)

var loginPrefetchScript = goredis.NewScript(`
local s = false
if ARGV[2] == '1' then
	local sid = redis.call('GET', KEYS[1])
	if sid then
		s = redis.call('GET', ARGV[1] .. sid)
	end
end
local lite = 0
if ARGV[3] == '1' then
	lite = redis.call('EXISTS', KEYS[2])
end
local tl = -1
local nextIdx = 3
if ARGV[4] == '1' then
	tl = redis.call('EXISTS', KEYS[nextIdx])
	nextIdx = nextIdx + 1
end
local us = false
if ARGV[5] == '1' then
	if lite == 0 then
		us = redis.call('GET', KEYS[nextIdx])
	end
end
return {s, lite, tl, us}
`)

// TwoFactorLoginPrefetchResult transporte le résultat d'un préchargement L1 en 1 RTT
// (optionnellement couplé au verrou anti-rejeu TOTP et à la suppression de la PreAuthSession).
type TwoFactorLoginPrefetchResult struct {
	IsFresh         bool
	DelErr          error
	UserAuthRaw     string
	HasUserAuth     bool
	SessionRaw      string
	HasSession      bool
	HasUserLite     bool
	HasTimeline     bool
	TimelineChecked bool
	UserSettingsRaw string
	HasUserSettings bool
	SettingsChecked bool
}

// LoginCommitRequest décrit toutes les écritures L1 + Write-Behind à regrouper en 1 pipeline final.
type LoginCommitRequest struct {
	Session         any
	SessionID       int64
	UserID          int64
	SessionIndexKey string
	EnqueueItems    []EnqueueItem

	HealUserAuth bool
	UserAuthData any

	WriteSpeedCache   bool
	SpeedLexMember    string
	SpeedUserLiteData any
	WriteLangIndex    bool
	SpeedLang         int

	HealUserSettings bool
	UserSettingsData any

	MarkTimelineEmpty   bool
	TimelineEmptyMarker string
}

// LoginCommitResult expose les erreurs par opération afin de préserver exactement la télémétrie logs.
type LoginCommitResult struct {
	SessionErr      error
	UserAuthErr     error
	SpeedLexErr     error
	SpeedLiteErr    error
	SpeedLangErr    error
	EnqueueErr      error
	UserSettingsErr error
	TimelineErr     error
}

func shouldFallbackLua(err error) bool {
	if err == nil {
		return false
	}
	if numan_error.Is(err, goredis.Nil) {
		return true
	}
	return strings.Contains(err.Error(), "CROSSSLOT")
}

func sameCollectionClient(c *Collection, target goredis.UniversalClient) bool {
	return c != nil && c.IsReady() && c.client == target
}

func buildSessionIndexKey(prefix string, userID int64, firebaseInstallationID string) string {
	var stack [96]byte
	buf := stack[:0]
	buf = append(buf, prefix...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	buf = append(buf, ':')
	buf = append(buf, firebaseInstallationID...)
	return string(buf)
}

func boolFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// ConsumeTOTPAndDeletePreAuth pose atomiquement le verrou anti-rejeu TOTP (SET NX PX) et supprime
// la PreAuthSession en 1 RTT (Lua sur Standalone/Sentinel, fallback Cluster-safe / FakeRedisServer).
func ConsumeTOTPAndDeletePreAuth(ctx context.Context, replayID string, replayTTL time.Duration, preAuthToken string) (bool, error, error) {
	if err := PreAuth.checkReady(); err != nil {
		return false, nil, err
	}
	ttl := replayTTL
	if ttl <= 0 {
		ttl = PreAuth.DefaultTTL
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 90000
	}

	replayKey := PreAuth.Prefix + ":" + replayID
	preAuthKey := PreAuth.Prefix + ":" + preAuthToken

	if !redisgo.IsClusterClient(PreAuth.client) {
		res, errLua := totpConsumeAndDelScript.Run(ctx, PreAuth.client, []string{replayKey, preAuthKey}, ttlMs).Int64()
		if errLua == nil {
			return res == 1, nil, nil
		}
		if !shouldFallbackLua(errLua) {
			return false, nil, errLua
		}
	}

	ok, errSet := PreAuth.client.SetNX(ctx, replayKey, 1, ttl).Result()
	if errSet != nil {
		return false, nil, errSet
	}
	if !ok {
		return false, nil, nil
	}
	delErr := PreAuth.client.Del(ctx, preAuthKey).Err()
	return true, delErr, nil
}

// ConsumeTOTPAndPrefetchLogin combine en 1 RTT atomique le verrou anti-rejeu TOTP, la suppression
// de la PreAuthSession et le préchargement L1 (UsersAuth, SessionIndex->Session, EXISTS UsersLite,
// et si même client : EXISTS UserTimeline + GET UserSettings conditionnel).
func ConsumeTOTPAndPrefetchLogin(
	ctx context.Context,
	replayID string,
	replayTTL time.Duration,
	preAuthToken string,
	userID int64,
	firebaseInstallationID string,
) (TwoFactorLoginPrefetchResult, error) {
	var out TwoFactorLoginPrefetchResult
	if err := PreAuth.checkReady(); err != nil {
		return out, err
	}

	ttl := replayTTL
	if ttl <= 0 {
		ttl = PreAuth.DefaultTTL
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 90000
	}

	client := PreAuth.client
	replayKey := PreAuth.Prefix + ":" + replayID
	preAuthKey := PreAuth.Prefix + ":" + preAuthToken

	hasUserAuth := userID > 0 && sameCollectionClient(UsersAuth, client)
	userAuthKey := "_"
	if hasUserAuth {
		userAuthKey = UsersAuth.KeyInt64(userID)
	}

	hasSession := userID > 0 && firebaseInstallationID != "" &&
		sameCollectionClient(SessionIndexes, client) && sameCollectionClient(Sessions, client)
	sessionIdxKey := "_"
	sessionPrefix := ""
	if hasSession {
		sessionIdxKey = buildSessionIndexKey(SessionIndexes.Prefix, userID, firebaseInstallationID)
		sessionPrefix = Sessions.Prefix + ":"
	}

	hasUserLite := userID > 0 && sameCollectionClient(UsersLite, client)
	userLiteKey := "_"
	if hasUserLite {
		userLiteKey = UsersLite.KeyInt64(userID)
	}

	hasTimeline := userID > 0 && sameCollectionClient(UserTimeline, client)
	hasSettings := userID > 0 && sameCollectionClient(UserSettings, client)

	if !redisgo.IsClusterClient(client) {
		var keysBuf [7]string
		keys := append(keysBuf[:0], replayKey, preAuthKey, userAuthKey, sessionIdxKey, userLiteKey)
		if hasTimeline {
			keys = append(keys, UserTimeline.KeyInt64(userID))
		}
		if hasSettings {
			keys = append(keys, UserSettings.KeyInt64(userID))
		}

		vals, errLua := totpConsumeAndLoginPrefetchScript.Run(
			ctx, client, keys,
			ttlMs,
			sessionPrefix,
			boolFlag(hasUserAuth),
			boolFlag(hasSession),
			boolFlag(hasUserLite),
			boolFlag(hasTimeline),
			boolFlag(hasSettings),
		).Slice()
		if errLua == nil {
			if len(vals) == 0 {
				return out, nil
			}
			fresh, _ := vals[0].(int64)
			if fresh != 1 {
				return out, nil
			}
			out.IsFresh = true
			if len(vals) >= 2 {
				if raw, ok := vals[1].(string); ok && len(raw) > 0 {
					out.UserAuthRaw = raw
					out.HasUserAuth = true
				}
			}
			if len(vals) >= 3 {
				if raw, ok := vals[2].(string); ok && len(raw) > 0 {
					out.SessionRaw = raw
					out.HasSession = true
				}
			}
			if len(vals) >= 4 {
				if v, ok := vals[3].(int64); ok && v > 0 {
					out.HasUserLite = true
				}
			}
			if len(vals) >= 5 {
				if v, ok := vals[4].(int64); ok && v >= 0 {
					out.TimelineChecked = true
					out.HasTimeline = v > 0
				}
			}
			if hasSettings && !out.HasUserLite {
				out.SettingsChecked = true
				if len(vals) >= 6 {
					if raw, ok := vals[5].(string); ok && len(raw) > 0 {
						out.UserSettingsRaw = raw
						out.HasUserSettings = true
					}
				}
			}
			return out, nil
		}
		if !shouldFallbackLua(errLua) {
			return out, errLua
		}
	}

	// Fallback Cluster-safe / FakeRedisServer : SETNX puis 1 pipeline de lecture/DEL.
	ok, errSet := client.SetNX(ctx, replayKey, 1, ttl).Result()
	if errSet != nil {
		return out, errSet
	}
	if !ok {
		return out, nil
	}
	out.IsFresh = true

	pipe := client.Pipeline()
	delCmd := pipe.Del(ctx, preAuthKey)
	var userCmd *goredis.StringCmd
	if hasUserAuth {
		userCmd = pipe.Get(ctx, userAuthKey)
	}
	var sessIdxCmd *goredis.StringCmd
	if hasSession {
		sessIdxCmd = pipe.Get(ctx, sessionIdxKey)
	}
	var liteCmd *goredis.IntCmd
	if hasUserLite {
		liteCmd = pipe.Exists(ctx, userLiteKey)
	}
	var tlCmd *goredis.IntCmd
	if hasTimeline {
		tlCmd = pipe.Exists(ctx, UserTimeline.KeyInt64(userID))
	}
	var usCmd *goredis.StringCmd
	if hasSettings {
		usCmd = pipe.Get(ctx, UserSettings.KeyInt64(userID))
	}
	_, _ = pipe.Exec(ctx)

	out.DelErr = delCmd.Err()
	if userCmd != nil {
		if raw, err := userCmd.Result(); err == nil && len(raw) > 0 {
			out.UserAuthRaw = raw
			out.HasUserAuth = true
		}
	}
	if liteCmd != nil {
		if v, err := liteCmd.Result(); err == nil && v > 0 {
			out.HasUserLite = true
		}
	}
	if tlCmd != nil {
		if v, err := tlCmd.Result(); err == nil {
			out.TimelineChecked = true
			out.HasTimeline = v > 0
		}
	}
	if usCmd != nil && !out.HasUserLite {
		out.SettingsChecked = true
		if raw, err := usCmd.Result(); err == nil && len(raw) > 0 {
			out.UserSettingsRaw = raw
			out.HasUserSettings = true
		}
	}
	if sessIdxCmd != nil {
		if sid, err := sessIdxCmd.Int64(); err == nil && sid > 0 {
			if raw, errGet := Sessions.GetRawStringInt64(ctx, sid); errGet == nil && len(raw) > 0 {
				out.SessionRaw = raw
				out.HasSession = true
			}
		}
	}

	return out, nil
}

// PrefetchLoginState précharge en 1 RTT L1 la session appareil (index -> objet), l'existence UsersLite,
// et (si même client) l'existence UserTimeline et UserSettings conditionnel.
func PrefetchLoginState(ctx context.Context, userID int64, firebaseInstallationID string) TwoFactorLoginPrefetchResult {
	var out TwoFactorLoginPrefetchResult
	out.IsFresh = true

	client := redisgo.CoreClient()
	if client == nil || userID <= 0 {
		return out
	}

	hasSession := firebaseInstallationID != "" &&
		sameCollectionClient(SessionIndexes, client) && sameCollectionClient(Sessions, client)
	sessionIdxKey := "_"
	sessionPrefix := ""
	if hasSession {
		sessionIdxKey = buildSessionIndexKey(SessionIndexes.Prefix, userID, firebaseInstallationID)
		sessionPrefix = Sessions.Prefix + ":"
	}

	hasUserLite := sameCollectionClient(UsersLite, client)
	userLiteKey := "_"
	if hasUserLite {
		userLiteKey = UsersLite.KeyInt64(userID)
	}

	hasTimeline := sameCollectionClient(UserTimeline, client)
	hasSettings := sameCollectionClient(UserSettings, client)

	if !redisgo.IsClusterClient(client) {
		var keysBuf [4]string
		keys := append(keysBuf[:0], sessionIdxKey, userLiteKey)
		if hasTimeline {
			keys = append(keys, UserTimeline.KeyInt64(userID))
		}
		if hasSettings {
			keys = append(keys, UserSettings.KeyInt64(userID))
		}

		vals, errLua := loginPrefetchScript.Run(
			ctx, client, keys,
			sessionPrefix,
			boolFlag(hasSession),
			boolFlag(hasUserLite),
			boolFlag(hasTimeline),
			boolFlag(hasSettings),
		).Slice()
		if errLua == nil {
			if len(vals) >= 1 {
				if raw, ok := vals[0].(string); ok && len(raw) > 0 {
					out.SessionRaw = raw
					out.HasSession = true
				}
			}
			if len(vals) >= 2 {
				if v, ok := vals[1].(int64); ok && v > 0 {
					out.HasUserLite = true
				}
			}
			if len(vals) >= 3 {
				if v, ok := vals[2].(int64); ok && v >= 0 {
					out.TimelineChecked = true
					out.HasTimeline = v > 0
				}
			}
			if hasSettings && !out.HasUserLite {
				out.SettingsChecked = true
				if len(vals) >= 4 {
					if raw, ok := vals[3].(string); ok && len(raw) > 0 {
						out.UserSettingsRaw = raw
						out.HasUserSettings = true
					}
				}
			}
			return out
		}
		if !shouldFallbackLua(errLua) {
			return out
		}
	}

	pipe := client.Pipeline()
	var sessIdxCmd *goredis.StringCmd
	if hasSession {
		sessIdxCmd = pipe.Get(ctx, sessionIdxKey)
	}
	var liteCmd *goredis.IntCmd
	if hasUserLite {
		liteCmd = pipe.Exists(ctx, userLiteKey)
	}
	var tlCmd *goredis.IntCmd
	if hasTimeline {
		tlCmd = pipe.Exists(ctx, UserTimeline.KeyInt64(userID))
	}
	var usCmd *goredis.StringCmd
	if hasSettings {
		usCmd = pipe.Get(ctx, UserSettings.KeyInt64(userID))
	}
	_, _ = pipe.Exec(ctx)

	if liteCmd != nil {
		if v, err := liteCmd.Result(); err == nil && v > 0 {
			out.HasUserLite = true
		}
	}
	if tlCmd != nil {
		if v, err := tlCmd.Result(); err == nil {
			out.TimelineChecked = true
			out.HasTimeline = v > 0
		}
	}
	if usCmd != nil && !out.HasUserLite {
		out.SettingsChecked = true
		if raw, err := usCmd.Result(); err == nil && len(raw) > 0 {
			out.UserSettingsRaw = raw
			out.HasUserSettings = true
		}
	}
	if sessIdxCmd != nil {
		if sid, err := sessIdxCmd.Int64(); err == nil && sid > 0 {
			if raw, errGet := Sessions.GetRawStringInt64(ctx, sid); errGet == nil && len(raw) > 0 {
				out.SessionRaw = raw
				out.HasSession = true
			}
		}
	}

	return out
}

// CommitLoginState exécute en un seul pipeline Redis Core (et un pipeline Objects en parallèle si distinct)
// la sauvegarde de session L1, les réhydratations L1 différées (UsersAuth, SpeedCache, UserSettings,
// UserTimeline) et l'enfilement Write-Behind (EnqueueItems).
func CommitLoginState(ctx context.Context, req LoginCommitRequest) LoginCommitResult {
	var res LoginCommitResult

	coreClient := redisgo.CoreClient()
	if coreClient == nil {
		res.SessionErr = ErrNotInitialized
		res.EnqueueErr = numan_error.NewInternal(numan_error.New("redis core client not initialized"))
		return res
	}

	// Sérialisation MsgPack poolée avant ouverture du pipeline.
	var (
		sessBuf     *bytes.Buffer
		userAuthBuf *bytes.Buffer
		userLiteBuf *bytes.Buffer
		settingsBuf *bytes.Buffer
	)
	defer func() {
		releaseMsgPackBuf(sessBuf)
		releaseMsgPackBuf(userAuthBuf)
		releaseMsgPackBuf(userLiteBuf)
		releaseMsgPackBuf(settingsBuf)
	}()

	var err error
	if Sessions != nil && Sessions.IsReady() {
		sessBuf, err = marshalMsgPackToBuf(req.Session)
		if err != nil {
			res.SessionErr = err
		}
	} else {
		res.SessionErr = ErrNotInitialized
	}

	if req.HealUserAuth && UsersAuth != nil && UsersAuth.IsReady() && req.UserID > 0 {
		userAuthBuf, err = marshalMsgPackToBuf(req.UserAuthData)
		if err != nil {
			res.UserAuthErr = err
		}
	}

	if req.WriteSpeedCache && UsersLite != nil && UsersLite.IsReady() && req.UserID > 0 {
		userLiteBuf, err = marshalMsgPackToBuf(req.SpeedUserLiteData)
		if err != nil {
			res.SpeedLiteErr = err
		}
	}

	if req.HealUserSettings && UserSettings != nil && UserSettings.IsReady() && req.UserID > 0 {
		settingsBuf, err = marshalMsgPackToBuf(req.UserSettingsData)
		if err != nil {
			res.UserSettingsErr = err
		}
	}

	// Encodage JSON poolé des événements Write-Behind (identique à EnqueueDBBatch).
	type encodedSpan struct {
		shardID int
		start   int
		end     int
	}
	var (
		enqueueBuf   *bytes.Buffer
		enqueueSpans []encodedSpan
		nowMs        int64
	)
	if len(req.EnqueueItems) > 0 {
		nowMs = domain.NowMillis()
		enqueueBuf = asyncBatchBufPool.Get().(*bytes.Buffer)
		enqueueBuf.Reset()
		defer func() {
			if enqueueBuf.Cap() <= 1<<20 {
				asyncBatchBufPool.Put(enqueueBuf)
			}
		}()
		enc := json.NewEncoder(enqueueBuf)
		var stackSpans [4]encodedSpan
		if len(req.EnqueueItems) <= len(stackSpans) {
			enqueueSpans = stackSpans[:0]
		} else {
			enqueueSpans = make([]encodedSpan, 0, len(req.EnqueueItems))
		}
		var event AsyncEvent
		event.Timestamp = nowMs
		for _, it := range req.EnqueueItems {
			event.ID = it.ID
			event.Type = it.Entity
			event.Action = it.Action
			event.Payload = it.Data
			event.Targets = it.Target

			start := enqueueBuf.Len()
			if errEnc := enc.Encode(&event); errEnc != nil {
				res.EnqueueErr = numan_error.NewInternal(errEnc)
				enqueueSpans = nil
				break
			}
			end := enqueueBuf.Len()
			if end > start && enqueueBuf.Bytes()[end-1] == '\n' {
				end--
			}
			keyForSharding := it.ID
			if it.PartitionKey != 0 {
				keyForSharding = it.PartitionKey
			}
			enqueueSpans = append(enqueueSpans, encodedSpan{
				shardID: int(getShardID(keyForSharding)),
				start:   start,
				end:     end,
			})
		}
	}

	needObjSettings := settingsBuf != nil
	needObjTimeline := req.MarkTimelineEmpty && UserTimeline != nil && UserTimeline.IsReady() && req.UserID > 0

	var objClient goredis.UniversalClient
	if needObjSettings {
		objClient = UserSettings.client
	} else if needObjTimeline {
		objClient = UserTimeline.client
	}
	objectsInline := (needObjSettings || needObjTimeline) && objClient == coreClient

	pipe := coreClient.Pipeline()

	var (
		sessObjCmd  *goredis.StatusCmd
		sessIdxCmd  *goredis.StatusCmd
		userAuthCmd *goredis.StatusCmd
		lexCmd      *goredis.IntCmd
		liteCmd     *goredis.StatusCmd
		langCmd     *goredis.IntCmd
		settingsCmd *goredis.StatusCmd
		tlZAddCmd   *goredis.IntCmd
		tlExpCmd    *goredis.BoolCmd
	)

	if sessBuf != nil {
		sessObjCmd = pipe.Set(ctx, Sessions.KeyInt64(req.SessionID), sessBuf.Bytes(), Sessions.DefaultTTL)
		if req.SessionIndexKey != "" && sameCollectionClient(SessionIndexes, coreClient) {
			sessIdxCmd = pipe.Set(ctx, SessionIndexes.Prefix+":"+req.SessionIndexKey, req.SessionID, SessionIndexes.DefaultTTL)
		}
	}

	if userAuthBuf != nil && sameCollectionClient(UsersAuth, coreClient) {
		userAuthCmd = pipe.Set(ctx, UsersAuth.KeyInt64(req.UserID), userAuthBuf.Bytes(), UsersAuth.DefaultTTL)
	}

	if req.WriteSpeedCache {
		if req.SpeedLexMember != "" && sameCollectionClient(UsersLex, coreClient) {
			lexCmd = pipe.ZAdd(ctx, UsersLex.Prefix+":"+variables.LexicographicGlobalKey, goredis.Z{Score: 0, Member: req.SpeedLexMember})
		}
		if userLiteBuf != nil && sameCollectionClient(UsersLite, coreClient) {
			liteCmd = pipe.Set(ctx, UsersLite.KeyInt64(req.UserID), userLiteBuf.Bytes(), UsersLite.DefaultTTL)
		}
		if req.WriteLangIndex && req.SpeedLang >= 0 && sameCollectionClient(UsersLang, coreClient) {
			langCmd = pipe.SAdd(ctx, UsersLang.KeyInt64(int64(req.SpeedLang)), req.UserID)
		}
	}

	var enqueueCmdsStack [9]goredis.Cmder
	enqueueCmds := enqueueCmdsStack[:0]
	if len(enqueueSpans) > 0 {
		rawSlab := enqueueBuf.Bytes()
		if len(enqueueSpans) == 1 {
			sp := enqueueSpans[0]
			qKey := QueueShardKey(sp.shardID)
			sKey := StatsShardKey(sp.shardID)
			enqueueCmds = append(enqueueCmds,
				pipe.RPush(ctx, qKey, rawSlab[sp.start:sp.end]),
				pipe.HIncrBy(ctx, sKey, "count", 1),
				pipe.HSetNX(ctx, sKey, "ts", nowMs),
			)
		} else {
			shardGroups := make(map[int][]any, len(enqueueSpans))
			for _, sp := range enqueueSpans {
				shardGroups[sp.shardID] = append(shardGroups[sp.shardID], rawSlab[sp.start:sp.end])
			}
			for shardID, payloads := range shardGroups {
				qKey := QueueShardKey(shardID)
				sKey := StatsShardKey(shardID)
				enqueueCmds = append(enqueueCmds,
					pipe.RPush(ctx, qKey, payloads...),
					pipe.HIncrBy(ctx, sKey, "count", int64(len(payloads))),
					pipe.HSetNX(ctx, sKey, "ts", nowMs),
				)
			}
		}
	}

	if objectsInline {
		if needObjSettings {
			settingsCmd = pipe.Set(ctx, UserSettings.KeyInt64(req.UserID), settingsBuf.Bytes(), UserSettings.DefaultTTL)
		}
		if needObjTimeline {
			tlKey := UserTimeline.KeyInt64(req.UserID)
			tlZAddCmd = pipe.ZAdd(ctx, tlKey, goredis.Z{Score: 0, Member: req.TimelineEmptyMarker})
			if UserTimeline.DefaultTTL > 0 {
				tlExpCmd = pipe.Expire(ctx, tlKey, UserTimeline.DefaultTTL)
			}
		}
	}

	// Si ObjectsClient est distinct de CoreClient, on exécute les 2 pipelines en parallèle (1 RTT wall time).
	var wg sync.WaitGroup
	if (needObjSettings || needObjTimeline) && !objectsInline && objClient != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			objPipe := objClient.Pipeline()
			var oSettingsCmd *goredis.StatusCmd
			var oTlZAddCmd *goredis.IntCmd
			var oTlExpCmd *goredis.BoolCmd
			if needObjSettings && UserSettings.client == objClient {
				oSettingsCmd = objPipe.Set(ctx, UserSettings.KeyInt64(req.UserID), settingsBuf.Bytes(), UserSettings.DefaultTTL)
			}
			if needObjTimeline && UserTimeline.client == objClient {
				tlKey := UserTimeline.KeyInt64(req.UserID)
				oTlZAddCmd = objPipe.ZAdd(ctx, tlKey, goredis.Z{Score: 0, Member: req.TimelineEmptyMarker})
				if UserTimeline.DefaultTTL > 0 {
					oTlExpCmd = objPipe.Expire(ctx, tlKey, UserTimeline.DefaultTTL)
				}
			}
			_, _ = objPipe.Exec(ctx)
			if oSettingsCmd != nil {
				res.UserSettingsErr = oSettingsCmd.Err()
			}
			if oTlZAddCmd != nil && oTlZAddCmd.Err() != nil {
				res.TimelineErr = oTlZAddCmd.Err()
			} else if oTlExpCmd != nil && oTlExpCmd.Err() != nil {
				res.TimelineErr = oTlExpCmd.Err()
			}
		}()
	}

	_, _ = pipe.Exec(ctx)
	wg.Wait()

	if sessObjCmd != nil && sessObjCmd.Err() != nil {
		res.SessionErr = sessObjCmd.Err()
	} else if sessIdxCmd != nil && sessIdxCmd.Err() != nil {
		res.SessionErr = sessIdxCmd.Err()
	}
	if userAuthCmd != nil {
		res.UserAuthErr = userAuthCmd.Err()
	}
	if lexCmd != nil {
		res.SpeedLexErr = lexCmd.Err()
	}
	if liteCmd != nil {
		res.SpeedLiteErr = liteCmd.Err()
	}
	if langCmd != nil {
		res.SpeedLangErr = langCmd.Err()
	}
	for _, cmd := range enqueueCmds {
		if cmdErr := cmd.Err(); cmdErr != nil {
			res.EnqueueErr = numan_error.NewInternal(cmdErr)
			break
		}
	}
	if objectsInline {
		if settingsCmd != nil {
			res.UserSettingsErr = settingsCmd.Err()
		}
		if tlZAddCmd != nil && tlZAddCmd.Err() != nil {
			res.TimelineErr = tlZAddCmd.Err()
		} else if tlExpCmd != nil && tlExpCmd.Err() != nil {
			res.TimelineErr = tlExpCmd.Err()
		}
	}

	return res
}
