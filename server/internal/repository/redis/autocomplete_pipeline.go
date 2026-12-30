package redis

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// AutocompleteTextL1Result transporte les payloads bruts MsgPack et flags de présence
// extraits du cache L1 pour l'autocomplétion globale (utilisateurs & communautés),
// en préservant strictement l'ordre lexicographique.
type AutocompleteTextL1Result struct {
	UserIDs       []int64
	UserRaws      []string
	UserOnline    []bool
	CommunityIDs  []int64
	CommunityRaws []string
	UsersErr      error
	CommErr       error
}

// autocompleteTextL1Script exécute en 1 seul RTT sur Standalone/Sentinel :
// 1. ZRANGEBYLEX sur l'index utilisateurs + extraction IDs + MGET UsersLite (+ MGET Presence si même tier)
// 2. ZRANGEBYLEX sur l'index communautés + extraction IDs + MGET SpeedCommunity
// Format de retour plat :
// { uCount, (uID, uRaw, uOnline)*uCount, cCount, (cID, cRaw)*cCount }
// Les IDs <= 15 chiffres sont renvoyés en entier (0 alloc string Go), les IDs > 15 chiffres (Snowflake 64-bit) en string.
var autocompleteTextL1Script = goredis.NewScript(`
local function parse_lex_id(s)
	local sep = string.find(s, ":", 1, true)
	if not sep then return nil end
	if string.find(s, ":", sep + 1, true) then return nil end
	local id_str = string.sub(s, sep + 1)
	if not string.match(id_str, "^-?%d+$") then return nil end
	if string.match(id_str, "^-?0+$") then return nil end
	return id_str
end

local function push_id(out, id_str)
	if #id_str <= 15 then
		out[#out+1] = tonumber(id_str)
	else
		out[#out+1] = id_str
	end
end

local min_lex = ARGV[1]
local max_lex = ARGV[2]
local offset = ARGV[3]
local limit = ARGV[4]
local user_prefix = ARGV[5]
local comm_prefix = ARGV[6]
local pres_prefix = ARGV[7]

local out = {0}
local u_count = 0

local u_lex = redis.call('ZRANGEBYLEX', KEYS[1], min_lex, max_lex, 'LIMIT', offset, limit)
if #u_lex > 0 then
	local u_ids = {}
	local u_keys = {}
	local p_keys = nil
	if pres_prefix ~= '' then
		p_keys = {}
	end
	for i = 1, #u_lex do
		local id_str = parse_lex_id(u_lex[i])
		if id_str then
			u_ids[#u_ids+1] = id_str
			u_keys[#u_keys+1] = user_prefix .. ':' .. id_str
			if p_keys then
				p_keys[#p_keys+1] = pres_prefix .. ':' .. id_str
			end
		end
	end
	if #u_keys > 0 then
		local u_vals = redis.call('MGET', unpack(u_keys))
		local p_vals = nil
		if p_keys then
			p_vals = redis.call('MGET', unpack(p_keys))
		end
		for i = 1, #u_ids do
			local raw = u_vals[i]
			if raw ~= false and raw ~= nil then
				u_count = u_count + 1
				push_id(out, u_ids[i])
				out[#out+1] = raw
				if p_vals and p_vals[i] ~= false and p_vals[i] ~= nil then
					out[#out+1] = 1
				else
					out[#out+1] = 0
				end
			end
		end
	end
end
out[1] = u_count

local c_count_pos = #out + 1
out[c_count_pos] = 0
local c_count = 0

local c_lex = redis.call('ZRANGEBYLEX', KEYS[2], min_lex, max_lex, 'LIMIT', offset, limit)
if #c_lex > 0 then
	local c_ids = {}
	local c_keys = {}
	for i = 1, #c_lex do
		local id_str = parse_lex_id(c_lex[i])
		if id_str then
			c_ids[#c_ids+1] = id_str
			c_keys[#c_keys+1] = comm_prefix .. ':' .. id_str
		end
	end
	if #c_keys > 0 then
		local c_vals = redis.call('MGET', unpack(c_keys))
		for i = 1, #c_ids do
			local raw = c_vals[i]
			if raw ~= false and raw ~= nil then
				c_count = c_count + 1
				push_id(out, c_ids[i])
				out[#out+1] = raw
			end
		end
	end
end
out[c_count_pos] = c_count

return out
`)

func parseLexMemberID(lexStr string) int64 {
	_, idPart, ok := strings.Cut(lexStr, ":")
	if !ok || strings.IndexByte(idPart, ':') >= 0 {
		return 0
	}
	parsedID, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		return 0
	}
	return parsedID
}

func parseLuaAutocompleteID(v any) int64 {
	switch id := v.(type) {
	case int64:
		return id
	case string:
		n, err := strconv.ParseInt(id, 10, 64)
		if err == nil {
			return n
		}
	}
	return 0
}

func mgetExistsInt64Slab(ctx context.Context, c *Collection, ids []int64) ([]bool, error) {
	if c == nil {
		return nil, ErrNotInitialized
	}
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	keys := buildInt64KeysSlab(c.Prefix, ids)
	vals, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, err
	}
	found := make([]bool, len(vals))
	for i, v := range vals {
		if v != nil {
			found[i] = true
		}
	}
	return found, nil
}

// AutocompleteTextL1 résout en un minimum de RTT Redis L1 les utilisateurs, leur statut
// de présence et les communautés correspondant à `lowerPrefix` (déjà en minuscules).
// - Standalone/Sentinel : 1 RTT via EVALSHA (et 1 RTT supplémentaire sur Tier 3 PubSub uniquement si Presence est isolé).
// - Cluster / Multi-tier partiel : 2 RTT pipelinés/parallèles, Cluster-safe sans CROSSSLOT.
func AutocompleteTextL1(ctx context.Context, lexGlobalKey, lowerPrefix string, offset, limit int64) AutocompleteTextL1Result {
	var res AutocompleteTextL1Result
	if lowerPrefix == "" {
		return res
	}

	minLex := "[" + lowerPrefix
	maxLex := "[" + lowerPrefix + "\xff"

	// ── FAST-PATH STANDALONE / SENTINEL (1 RTT LUA) ─────────────────────────
	if UsersLex != nil && UsersLite != nil && CommunitiesLex != nil && SpeedCommunity != nil &&
		UsersLex.checkReady() == nil && UsersLite.checkReady() == nil &&
		CommunitiesLex.checkReady() == nil && SpeedCommunity.checkReady() == nil &&
		UsersLex.client == UsersLite.client &&
		UsersLex.client == CommunitiesLex.client &&
		UsersLex.client == SpeedCommunity.client &&
		!redisgo.IsClusterClient(UsersLex.client) {

		samePresenceTier := Presence != nil && Presence.checkReady() == nil && Presence.client == UsersLex.client
		presPrefix := ""
		if samePresenceTier {
			presPrefix = Presence.Prefix
		}

		keys := []string{
			UsersLex.Prefix + ":" + lexGlobalKey,
			CommunitiesLex.Prefix + ":" + lexGlobalKey,
		}
		rawSlice, errLua := autocompleteTextL1Script.Run(
			ctx,
			UsersLex.client,
			keys,
			minLex,
			maxLex,
			offset,
			limit,
			UsersLite.Prefix,
			SpeedCommunity.Prefix,
			presPrefix,
		).Slice()

		if errLua == nil && len(rawSlice) >= 2 {
			uCount64, okU := rawSlice[0].(int64)
			if okU && uCount64 >= 0 {
				uCount := int(uCount64)
				cCountIdx := 1 + uCount*3
				if cCountIdx < len(rawSlice) {
					cCount64, okC := rawSlice[cCountIdx].(int64)
					if okC && cCount64 >= 0 && cCountIdx+1+int(cCount64)*2 <= len(rawSlice) {
						cCount := int(cCount64)
						if uCount > 0 {
							res.UserIDs = make([]int64, 0, uCount)
							res.UserRaws = make([]string, 0, uCount)
							if samePresenceTier {
								res.UserOnline = make([]bool, 0, uCount)
							}
							pos := 1
							for i := 0; i < uCount; i++ {
								uid := parseLuaAutocompleteID(rawSlice[pos])
								raw, okStr := rawSlice[pos+1].(string)
								onlineInt, _ := rawSlice[pos+2].(int64)
								pos += 3
								if uid == 0 || !okStr {
									continue
								}
								res.UserIDs = append(res.UserIDs, uid)
								res.UserRaws = append(res.UserRaws, raw)
								if samePresenceTier {
									res.UserOnline = append(res.UserOnline, onlineInt != 0)
								}
							}
						}
						if cCount > 0 {
							res.CommunityIDs = make([]int64, 0, cCount)
							res.CommunityRaws = make([]string, 0, cCount)
							pos := cCountIdx + 1
							for i := 0; i < cCount; i++ {
								cid := parseLuaAutocompleteID(rawSlice[pos])
								raw, okStr := rawSlice[pos+1].(string)
								pos += 2
								if cid == 0 || !okStr {
									continue
								}
								res.CommunityIDs = append(res.CommunityIDs, cid)
								res.CommunityRaws = append(res.CommunityRaws, raw)
							}
						}
						// Tier 3 PubSub isolé : 1 MGET slab dédié uniquement si des utilisateurs ont été trouvés.
						if !samePresenceTier && len(res.UserIDs) > 0 {
							if flags, errPres := mgetExistsInt64Slab(ctx, Presence, res.UserIDs); errPres == nil && len(flags) == len(res.UserIDs) {
								res.UserOnline = flags
							} else {
								res.UserOnline = make([]bool, len(res.UserIDs))
							}
						}
						return res
					}
				}
			}
		}
	}

	// ── FALLBACK CLUSTER-SAFE / MULTI-TIER (2 RTT PIPELINÉS/PARALLÈLES) ─────
	var (
		userLexList []string
		commLexList []string
	)

	// RTT 1 : Pipeline des 2 ZRangeByLex lorsque sur le même client (Cluster-safe).
	if UsersLex != nil && CommunitiesLex != nil &&
		UsersLex.checkReady() == nil && CommunitiesLex.checkReady() == nil &&
		UsersLex.client == CommunitiesLex.client {
		opt := &goredis.ZRangeBy{
			Min:    minLex,
			Max:    maxLex,
			Offset: offset,
			Count:  limit,
		}
		pipe := UsersLex.client.Pipeline()
		uCmd := pipe.ZRangeByLex(ctx, UsersLex.Prefix+":"+lexGlobalKey, opt)
		cCmd := pipe.ZRangeByLex(ctx, CommunitiesLex.Prefix+":"+lexGlobalKey, opt)
		_, _ = pipe.Exec(ctx)
		userLexList, res.UsersErr = uCmd.Result()
		commLexList, res.CommErr = cCmd.Result()
		if numan_error.Is(res.UsersErr, goredis.Nil) {
			res.UsersErr = nil
		}
		if numan_error.Is(res.CommErr, goredis.Nil) {
			res.CommErr = nil
		}
	} else {
		if UsersLex == nil {
			res.UsersErr = ErrNotInitialized
		} else {
			userLexList, res.UsersErr = UsersLex.ZRangeByLex(ctx, lexGlobalKey, lowerPrefix, offset, limit)
		}
		if CommunitiesLex == nil {
			res.CommErr = ErrNotInitialized
		} else {
			commLexList, res.CommErr = CommunitiesLex.ZRangeByLex(ctx, lexGlobalKey, lowerPrefix, offset, limit)
		}
	}

	var userCandidateIDs []int64
	if res.UsersErr == nil && len(userLexList) > 0 {
		userCandidateIDs = make([]int64, 0, len(userLexList))
		for _, s := range userLexList {
			if id := parseLexMemberID(s); id != 0 {
				userCandidateIDs = append(userCandidateIDs, id)
			}
		}
	}

	var commCandidateIDs []int64
	if res.CommErr == nil && len(commLexList) > 0 {
		commCandidateIDs = make([]int64, 0, len(commLexList))
		for _, s := range commLexList {
			if id := parseLexMemberID(s); id != 0 {
				commCandidateIDs = append(commCandidateIDs, id)
			}
		}
	}

	if len(userCandidateIDs) == 0 && len(commCandidateIDs) == 0 {
		return res
	}

	// RTT 2 : Hydratation parallèle UsersLite + Presence + SpeedCommunity.
	var (
		userRaws      []string
		userFound     []bool
		errUserMGet   error
		presenceFlags []bool
		commRaws      []string
		commFound     []bool
		errCommMGet   error
		wg            sync.WaitGroup
	)

	if len(userCandidateIDs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if flags, errPres := mgetExistsInt64Slab(ctx, Presence, userCandidateIDs); errPres == nil && len(flags) == len(userCandidateIDs) {
				presenceFlags = flags
			} else {
				presenceFlags = make([]bool, len(userCandidateIDs))
			}
		}()
	}

	if len(commCandidateIDs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if SpeedCommunity == nil {
				errCommMGet = ErrNotInitialized
				return
			}
			commRaws, commFound, errCommMGet = SpeedCommunity.MGetInt64Strings(ctx, commCandidateIDs)
		}()
	}

	if len(userCandidateIDs) > 0 {
		if UsersLite == nil {
			errUserMGet = ErrNotInitialized
		} else {
			userRaws, userFound, errUserMGet = UsersLite.MGetInt64Strings(ctx, userCandidateIDs)
		}
	}

	wg.Wait()

	if errUserMGet != nil {
		res.UsersErr = errUserMGet
	} else if len(userCandidateIDs) > 0 {
		res.UserIDs = make([]int64, 0, len(userCandidateIDs))
		res.UserRaws = make([]string, 0, len(userCandidateIDs))
		res.UserOnline = make([]bool, 0, len(userCandidateIDs))
		for i, uid := range userCandidateIDs {
			if i < len(userFound) && userFound[i] {
				res.UserIDs = append(res.UserIDs, uid)
				res.UserRaws = append(res.UserRaws, userRaws[i])
				online := i < len(presenceFlags) && presenceFlags[i]
				res.UserOnline = append(res.UserOnline, online)
			}
		}
	}

	if errCommMGet != nil {
		res.CommErr = errCommMGet
	} else if len(commCandidateIDs) > 0 {
		res.CommunityIDs = make([]int64, 0, len(commCandidateIDs))
		res.CommunityRaws = make([]string, 0, len(commCandidateIDs))
		for i, cid := range commCandidateIDs {
			if i < len(commFound) && commFound[i] {
				res.CommunityIDs = append(res.CommunityIDs, cid)
				res.CommunityRaws = append(res.CommunityRaws, commRaws[i])
			}
		}
	}

	return res
}
