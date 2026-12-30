package redis

import (
	"context"
	"strconv"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// buildStringKeysSlab construit un lot de clés "prefix:id" depuis des IDs déjà en string
// en 1 seule allocation []byte + 1 slice []string (zéro fmt.Sprintf, zéro ParseInt64).
func buildStringKeysSlab(prefix string, ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	totalLen := 0
	prefixLen := len(prefix) + 1
	for _, id := range ids {
		totalLen += prefixLen + len(id)
	}
	buf := make([]byte, 0, totalLen)
	ends := make([]int, len(ids))
	for i, id := range ids {
		buf = append(buf, prefix...)
		buf = append(buf, ':')
		buf = append(buf, id...)
		ends[i] = len(buf)
	}
	slab := unsafe.String(unsafe.SliceData(buf), len(buf))
	keys := make([]string, len(ids))
	start := 0
	for i, end := range ends {
		keys[i] = slab[start:end]
		start = end
	}
	return keys
}

// buildInt64StringsSlab formate un lot d'int64 en chaînes décimales dans un slab unique
// (1 allocation []byte + 1 slice []string au lieu de N appels strconv.FormatInt).
func buildInt64StringsSlab(ids []int64) []string {
	if len(ids) == 0 {
		return nil
	}
	buf := make([]byte, 0, len(ids)*20)
	ends := make([]int, len(ids))
	for i, id := range ids {
		buf = strconv.AppendInt(buf, id, 10)
		ends[i] = len(buf)
	}
	slab := unsafe.String(unsafe.SliceData(buf), len(buf))
	out := make([]string, len(ids))
	start := 0
	for i, end := range ends {
		out[i] = slab[start:end]
		start = end
	}
	return out
}

// BatchHSetRelationsForTarget écrit en 1 seule commande HSET (1 RTT, 100% Cluster-safe)
// les états relationnels `HSET speed_cache:relations:default:{targetID} {callerID} {state}`
// pour un lot de callerIDs vers un même targetID.
func BatchHSetRelationsForTarget(ctx context.Context, targetID int64, statesByCaller map[int64]int) error {
	if SpeedRelations == nil {
		return ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return err
	}
	if len(statesByCaller) == 0 {
		return nil
	}

	callerIDs := make([]int64, 0, len(statesByCaller))
	states := make([]int, 0, len(statesByCaller))
	for cid, st := range statesByCaller {
		callerIDs = append(callerIDs, cid)
		states = append(states, st)
	}
	fields := buildInt64StringsSlab(callerIDs)
	args := make([]any, 0, len(callerIDs)*2)
	for i := range callerIDs {
		args = append(args, fields[i], states[i])
	}
	return SpeedRelations.client.HSet(ctx, SpeedRelations.KeyInt64(targetID), args...).Err()
}

// ZAddManyMembersWithTTL insère un lot de membres avec le même score dans un ZSET et applique
// un TTL en 1 seul pipeline Redis (Cluster-safe : une seule clé ciblée).
func (c *Collection) ZAddManyMembersWithTTL(ctx context.Context, id any, score float64, members []string, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	key := c.Key(id)
	if len(members) == 0 {
		if ttl > 0 {
			return c.client.Expire(ctx, key, ttl).Err()
		}
		return nil
	}

	zMembers := make([]goredis.Z, len(members))
	for i, m := range members {
		zMembers[i] = goredis.Z{Score: score, Member: m}
	}

	pipe := c.client.Pipeline()
	zaddCmd := pipe.ZAdd(ctx, key, zMembers...)
	var expireCmd *goredis.BoolCmd
	if ttl > 0 {
		expireCmd = pipe.Expire(ctx, key, ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	if err := zaddCmd.Err(); err != nil {
		return err
	}
	if expireCmd != nil {
		if err := expireCmd.Err(); err != nil {
			return err
		}
	}
	return nil
}

// UsersLiteAndRelationsL1Result regroupe les lectures L1 pipelinées de UsersLite et SpeedRelations
// pour un appelant et un lot de targetIDs (utilisé par POST /conversation/suggest et POST /conversation/set).
type UsersLiteAndRelationsL1Result struct {
	UsersRaw       []string
	UsersFound     []bool
	UsersErr       error
	RelationsRaw   []string
	RelationsFound []bool
	RelationsErr   error
}

// GetUsersLiteAndRelationsFromCallerL1 lit en 1 seul RTT CoreClient (Pipeline) :
//   - UsersLite MGET pour `targetIDs`
//   - SpeedRelations HMGET(callerID, targetIDs...)
//
// Compatible Standalone, Sentinel, Cluster et FakeRedisServer/miniredis.
func GetUsersLiteAndRelationsFromCallerL1(ctx context.Context, callerID int64, targetIDs []int64) UsersLiteAndRelationsL1Result {
	var res UsersLiteAndRelationsL1Result
	n := len(targetIDs)
	if n == 0 {
		return res
	}

	usersReady := UsersLite != nil && UsersLite.IsReady()
	relsReady := SpeedRelations != nil && SpeedRelations.IsReady()

	if !usersReady {
		res.UsersErr = ErrNotInitialized
	}
	if !relsReady {
		res.RelationsErr = ErrNotInitialized
	}
	if !usersReady && !relsReady {
		return res
	}

	// Chemin nominal : les deux collections partagent RdbCore -> 1 seul pipeline RTT.
	if usersReady && relsReady && UsersLite.client == SpeedRelations.client {
		client := UsersLite.client
		isCluster := redisgo.IsClusterClient(client)
		userKeys := buildInt64KeysSlab(UsersLite.Prefix, targetIDs)
		relFields := buildInt64StringsSlab(targetIDs)

		pipe := client.Pipeline()
		var userMGetCmds []*goredis.SliceCmd
		var userGetCmds []*goredis.StringCmd
		if !isCluster {
			for start := 0; start < n; start += defaultBatchChunkSize {
				end := min(start+defaultBatchChunkSize, n)
				userMGetCmds = append(userMGetCmds, pipe.MGet(ctx, userKeys[start:end]...))
			}
		} else {
			userGetCmds = make([]*goredis.StringCmd, n)
			for i, k := range userKeys {
				userGetCmds[i] = pipe.Get(ctx, k)
			}
		}
		hmgetCmd := pipe.HMGet(ctx, SpeedRelations.KeyInt64(callerID), relFields...)

		_, _ = pipe.Exec(ctx)

		res.UsersRaw, res.UsersFound, res.UsersErr = extractMGetPipelineResult(n, isCluster, userMGetCmds, userGetCmds)
		res.RelationsRaw, res.RelationsFound, res.RelationsErr = extractHMGetResult(n, hmgetCmd)
		return res
	}

	if usersReady {
		res.UsersRaw, res.UsersFound, res.UsersErr = UsersLite.MGetInt64Strings(ctx, targetIDs)
	}
	if relsReady {
		fields := buildInt64StringsSlab(targetIDs)
		vals, err := SpeedRelations.client.HMGet(ctx, SpeedRelations.KeyInt64(callerID), fields...).Result()
		if err != nil {
			res.RelationsErr = err
		} else {
			res.RelationsRaw, res.RelationsFound = decodeAnySliceToStrings(n, vals)
		}
	}
	return res
}

// SuggestPhase1Result regroupe les lectures indépendantes de la phase 1 de SuggestContacts.
type SuggestPhase1Result struct {
	InboxConvIDs      []string
	InboxErr          error
	GroupParticipants []string
	GroupErr          error
	LexEntries        []string
	LexErr            error
}

// SuggestPhase1CorePipeline exécute en 1 seul RTT CoreClient (Pipeline) :
//   - UserInbox.ZRevRange(callerID, 0, -1) si fetchDMInbox == true
//   - ConvParticipants.SMembers(conversationID) si fetchGroupParticipants == true
//   - UsersLex.ZRangeByLex(lexKey, prefix, offset, limit) si lexPrefix != ""
func SuggestPhase1CorePipeline(
	ctx context.Context,
	fetchDMInbox bool,
	callerID int64,
	fetchGroupParticipants bool,
	conversationID int64,
	lexKey string,
	lexPrefix string,
	lexOffset int64,
	lexLimit int64,
) SuggestPhase1Result {
	var res SuggestPhase1Result

	var client goredis.UniversalClient
	sameClient := true
	pickClient := func(c *Collection) {
		if c == nil || !c.IsReady() {
			return
		}
		if client == nil {
			client = c.client
		} else if c.client != client {
			sameClient = false
		}
	}

	wantLex := lexPrefix != ""
	if fetchDMInbox {
		pickClient(UserInbox)
	}
	if fetchGroupParticipants {
		pickClient(ConvParticipants)
	}
	if wantLex {
		pickClient(UsersLex)
	}

	if sameClient && client != nil {
		pipe := client.Pipeline()
		var inboxCmd *goredis.StringSliceCmd
		var groupCmd *goredis.StringSliceCmd
		var lexCmd *goredis.StringSliceCmd

		if fetchDMInbox {
			if UserInbox != nil && UserInbox.IsReady() {
				inboxCmd = pipe.ZRevRange(ctx, UserInbox.KeyInt64(callerID), 0, -1)
			} else {
				res.InboxErr = ErrNotInitialized
			}
		}
		if fetchGroupParticipants {
			if ConvParticipants != nil && ConvParticipants.IsReady() {
				groupCmd = pipe.SMembers(ctx, ConvParticipants.KeyInt64(conversationID))
			} else {
				res.GroupErr = ErrNotInitialized
			}
		}
		if wantLex {
			if UsersLex != nil && UsersLex.IsReady() {
				lexCmd = pipe.ZRangeByLex(ctx, UsersLex.Key(lexKey), &goredis.ZRangeBy{
					Min:    "[" + lexPrefix,
					Max:    "[" + lexPrefix + "\xff",
					Offset: lexOffset,
					Count:  lexLimit,
				})
			} else {
				res.LexErr = ErrNotInitialized
			}
		}

		_, _ = pipe.Exec(ctx)

		if inboxCmd != nil {
			res.InboxConvIDs, res.InboxErr = inboxCmd.Result()
		}
		if groupCmd != nil {
			res.GroupParticipants, res.GroupErr = groupCmd.Result()
		}
		if lexCmd != nil {
			res.LexEntries, res.LexErr = lexCmd.Result()
		}
		return res
	}

	// Repli si les collections ne partagent pas le même client.
	if fetchDMInbox {
		if UserInbox != nil {
			res.InboxConvIDs, res.InboxErr = UserInbox.ZRevRange(ctx, callerID, 0, -1)
		} else {
			res.InboxErr = ErrNotInitialized
		}
	}
	if fetchGroupParticipants {
		if ConvParticipants != nil {
			res.GroupParticipants, res.GroupErr = ConvParticipants.SMembers(ctx, conversationID)
		} else {
			res.GroupErr = ErrNotInitialized
		}
	}
	if wantLex {
		if UsersLex != nil {
			res.LexEntries, res.LexErr = UsersLex.ZRangeByLex(ctx, lexKey, lexPrefix, lexOffset, lexLimit)
		} else {
			res.LexErr = ErrNotInitialized
		}
	}
	return res
}

// SuggestPhase2Result regroupe les lectures L1 pipelinées de la phase 2 de SuggestContacts.
type SuggestPhase2Result struct {
	ConvMetaRaw    []string
	ConvMetaFound  []bool
	ConvMetaErr    error
	UsersRaw       []string
	UsersFound     []bool
	UsersErr       error
	RelationsRaw   []string
	RelationsFound []bool
	RelationsErr   error
}

// SuggestPhase2CorePipeline exécute en 1 seul RTT CoreClient (Pipeline) :
//   - ConvMeta MGET pour `inboxConvIDs` (si non vide, clés construites par slab sans ParseInt64)
//   - UsersLite MGET pour `candidateIDs` (si non vide, clés construites par slab)
//   - SpeedRelations HMGET(callerID, candidateIDs...) (si non vide, champs construits par slab)
func SuggestPhase2CorePipeline(ctx context.Context, callerID int64, inboxConvIDs []string, candidateIDs []int64) SuggestPhase2Result {
	var res SuggestPhase2Result
	wantConvMeta := len(inboxConvIDs) > 0
	wantCandidates := len(candidateIDs) > 0
	if !wantConvMeta && !wantCandidates {
		return res
	}

	var client goredis.UniversalClient
	sameClient := true
	pickClient := func(c *Collection) {
		if c == nil || !c.IsReady() {
			return
		}
		if client == nil {
			client = c.client
		} else if c.client != client {
			sameClient = false
		}
	}

	if wantConvMeta {
		pickClient(ConvMeta)
	}
	if wantCandidates {
		pickClient(UsersLite)
		pickClient(SpeedRelations)
	}

	if sameClient && client != nil {
		isCluster := redisgo.IsClusterClient(client)
		pipe := client.Pipeline()

		var metaMGetCmds []*goredis.SliceCmd
		var metaGetCmds []*goredis.StringCmd
		if wantConvMeta {
			if ConvMeta != nil && ConvMeta.IsReady() {
				metaKeys := buildStringKeysSlab(ConvMeta.Prefix, inboxConvIDs)
				if !isCluster {
					for start := 0; start < len(metaKeys); start += defaultBatchChunkSize {
						end := min(start+defaultBatchChunkSize, len(metaKeys))
						metaMGetCmds = append(metaMGetCmds, pipe.MGet(ctx, metaKeys[start:end]...))
					}
				} else {
					metaGetCmds = make([]*goredis.StringCmd, len(metaKeys))
					for i, k := range metaKeys {
						metaGetCmds[i] = pipe.Get(ctx, k)
					}
				}
			} else {
				res.ConvMetaErr = ErrNotInitialized
			}
		}

		var userMGetCmds []*goredis.SliceCmd
		var userGetCmds []*goredis.StringCmd
		var relHMGetCmd *goredis.SliceCmd
		if wantCandidates {
			if UsersLite != nil && UsersLite.IsReady() {
				userKeys := buildInt64KeysSlab(UsersLite.Prefix, candidateIDs)
				if !isCluster {
					for start := 0; start < len(userKeys); start += defaultBatchChunkSize {
						end := min(start+defaultBatchChunkSize, len(userKeys))
						userMGetCmds = append(userMGetCmds, pipe.MGet(ctx, userKeys[start:end]...))
					}
				} else {
					userGetCmds = make([]*goredis.StringCmd, len(userKeys))
					for i, k := range userKeys {
						userGetCmds[i] = pipe.Get(ctx, k)
					}
				}
			} else {
				res.UsersErr = ErrNotInitialized
			}

			if SpeedRelations != nil && SpeedRelations.IsReady() {
				relFields := buildInt64StringsSlab(candidateIDs)
				relHMGetCmd = pipe.HMGet(ctx, SpeedRelations.KeyInt64(callerID), relFields...)
			} else {
				res.RelationsErr = ErrNotInitialized
			}
		}

		_, _ = pipe.Exec(ctx)

		if wantConvMeta && res.ConvMetaErr == nil {
			res.ConvMetaRaw, res.ConvMetaFound, res.ConvMetaErr = extractMGetPipelineResult(len(inboxConvIDs), isCluster, metaMGetCmds, metaGetCmds)
		}
		if wantCandidates && res.UsersErr == nil {
			res.UsersRaw, res.UsersFound, res.UsersErr = extractMGetPipelineResult(len(candidateIDs), isCluster, userMGetCmds, userGetCmds)
		}
		if wantCandidates && relHMGetCmd != nil {
			res.RelationsRaw, res.RelationsFound, res.RelationsErr = extractHMGetResult(len(candidateIDs), relHMGetCmd)
		}
		return res
	}

	// Repli si les clients diffèrent.
	if wantConvMeta {
		if ConvMeta != nil && ConvMeta.IsReady() {
			metaKeys := buildStringKeysSlab(ConvMeta.Prefix, inboxConvIDs)
			vals, err := mgetKeysClusterSafe(ctx, ConvMeta.client, metaKeys)
			if err != nil {
				res.ConvMetaErr = err
			} else {
				res.ConvMetaRaw, res.ConvMetaFound = decodeAnySliceToStrings(len(inboxConvIDs), vals)
			}
		} else {
			res.ConvMetaErr = ErrNotInitialized
		}
	}
	if wantCandidates {
		ulRes := GetUsersLiteAndRelationsFromCallerL1(ctx, callerID, candidateIDs)
		res.UsersRaw, res.UsersFound, res.UsersErr = ulRes.UsersRaw, ulRes.UsersFound, ulRes.UsersErr
		res.RelationsRaw, res.RelationsFound, res.RelationsErr = ulRes.RelationsRaw, ulRes.RelationsFound, ulRes.RelationsErr
	}
	return res
}

func extractMGetPipelineResult(n int, isCluster bool, mgetCmds []*goredis.SliceCmd, getCmds []*goredis.StringCmd) ([]string, []bool, error) {
	if n == 0 {
		return nil, nil, nil
	}
	raws := make([]string, n)
	found := make([]bool, n)
	if !isCluster {
		offset := 0
		for _, cmd := range mgetCmds {
			vals, err := cmd.Result()
			if err != nil {
				return nil, nil, err
			}
			for i, v := range vals {
				idx := offset + i
				if idx >= n || v == nil {
					continue
				}
				switch s := v.(type) {
				case string:
					raws[idx] = s
					found[idx] = true
				case []byte:
					raws[idx] = string(s)
					found[idx] = true
				}
			}
			offset += len(vals)
		}
		return raws, found, nil
	}

	for i, cmd := range getCmds {
		val, err := cmd.Result()
		if err != nil {
			if numan_error.Is(err, goredis.Nil) {
				continue
			}
			return nil, nil, err
		}
		raws[i] = val
		found[i] = true
	}
	return raws, found, nil
}

func extractHMGetResult(n int, cmd *goredis.SliceCmd) ([]string, []bool, error) {
	if n == 0 || cmd == nil {
		return nil, nil, nil
	}
	vals, err := cmd.Result()
	if err != nil {
		return nil, nil, err
	}
	raws, found := decodeAnySliceToStrings(n, vals)
	return raws, found, nil
}

func decodeAnySliceToStrings(n int, vals []any) ([]string, []bool) {
	raws := make([]string, n)
	found := make([]bool, n)
	limit := min(n, len(vals))
	for i := 0; i < limit; i++ {
		v := vals[i]
		if v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			raws[i] = s
			found[i] = true
		case []byte:
			raws[i] = string(s)
			found[i] = true
		}
	}
	return raws, found
}
