package redis

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// buildInt64KeysSlab construit un lot de clés "prefix:id" en 1 seule allocation []byte + 1 slice []string
// au lieu de N allocations de chaînes via KeyInt64.
func buildInt64KeysSlab(prefix string, ids []int64) []string {
	if len(ids) == 0 {
		return nil
	}
	buf := make([]byte, 0, len(ids)*(len(prefix)+20))
	ends := make([]int, len(ids))
	for i, id := range ids {
		buf = append(buf, prefix...)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, id, 10)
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

var batchHGetRelationsScript = goredis.NewScript(`
local prefix = ARGV[1]
local callerField = ARGV[2]
local out = {}
for i = 3, #ARGV do
	local v = redis.call('HGET', prefix .. ':' .. ARGV[i], callerField)
	if v ~= false and v ~= nil then
		out[#out+1] = i - 3
		out[#out+1] = v
	end
end
return out
`)

var batchGetMsgReactionsScript = goredis.NewScript(`
local countsPrefix = ARGV[1]
local userPrefix = ARGV[2]
local callerField = ARGV[3]
local out = {}
for i = 4, #ARGV do
	local id = ARGV[i]
	local counts = redis.call('HGETALL', countsPrefix .. ':' .. id)
	local ureact = redis.call('HGET', userPrefix .. ':' .. id, callerField)
	local hasCounts = (#counts > 0)
	local hasUser = (ureact ~= false and ureact ~= nil and ureact ~= '')
	if hasCounts or hasUser then
		out[#out+1] = i - 4
		if hasUser then out[#out+1] = ureact else out[#out+1] = '' end
		out[#out+1] = #counts
		for j = 1, #counts do
			out[#out+1] = counts[j]
		end
	end
end
return out
`)

// MemberSpeedCacheWrite décrit une écriture ConvMembers dans un pipeline Redis.
type MemberSpeedCacheWrite struct {
	ConversationID int64
	UserID         int64
	Data           any
}

// MGetCompositeInt64 lit un lot de clés "prefix:firstID:secondID" en 1 RTT (MGET Standalone ou Pipeline Cluster)
// sans fmt.Sprintf, sans map intermédiaire et sans copie string -> []byte.
func (c *Collection) MGetCompositeInt64(ctx context.Context, firstID int64, secondIDs []int64) ([]string, []bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, nil, err
	}
	if len(secondIDs) == 0 {
		return nil, nil, nil
	}
	keys := make([]string, len(secondIDs))
	for i, sid := range secondIDs {
		keys[i] = c.KeyCompositeInt64(firstID, sid)
	}
	vals, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, nil, err
	}
	raws := make([]string, len(vals))
	found := make([]bool, len(vals))
	for i, v := range vals {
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
	return raws, found, nil
}

// MGetExistsInt64 vérifie l'existence d'un lot de clés entières en 1 RTT sans allouer ni copier les valeurs.
func (c *Collection) MGetExistsInt64(ctx context.Context, ids []int64) ([]bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = c.KeyInt64(id)
	}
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

// MGetInt64Strings lit un lot de clés "prefix:id" en 1 RTT et retourne des slices alignées
// sans allocation de map ni copie []byte(str), en construisant toutes les clés dans un slab unique.
func (c *Collection) MGetInt64Strings(ctx context.Context, ids []int64) ([]string, []bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	keys := buildInt64KeysSlab(c.Prefix, ids)
	vals, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, nil, err
	}
	raws := make([]string, len(vals))
	found := make([]bool, len(vals))
	for i, v := range vals {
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
	return raws, found, nil
}

// BatchHGetRelations lit en 1 RTT l'état relationnel L1 `HGET speed_relations:{targetID} {callerID}`
// pour une liste de targetIDs. Utilise EVALSHA sur Standalone/Sentinel (1 seule commande, zéro allocation sur miss)
// et un pipeline Cluster-safe sinon. Les clés absentes ont found[i] == false.
func BatchHGetRelations(ctx context.Context, targetIDs []int64, callerID int64) ([]string, []bool, error) {
	if SpeedRelations == nil {
		return nil, nil, ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return nil, nil, err
	}
	if len(targetIDs) == 0 {
		return nil, nil, nil
	}

	callerField := strconv.FormatInt(callerID, 10)

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA au lieu de N commandes pipelinées.
	if len(targetIDs) > 1 && !redisgo.IsClusterClient(SpeedRelations.client) {
		args := make([]any, 2+len(targetIDs))
		args[0] = SpeedRelations.Prefix
		args[1] = callerField
		for i, tid := range targetIDs {
			args[2+i] = tid
		}
		res, errLua := batchHGetRelationsScript.Run(ctx, SpeedRelations.client, nil, args...).Slice()
		if errLua == nil {
			raws := make([]string, len(targetIDs))
			found := make([]bool, len(targetIDs))
			for j := 0; j+1 < len(res); j += 2 {
				idx, okIdx := res[j].(int64)
				if !okIdx || idx < 0 || int(idx) >= len(targetIDs) {
					continue
				}
				if s, okStr := res[j+1].(string); okStr {
					raws[idx] = s
					found[idx] = true
				}
			}
			return raws, found, nil
		}
	}

	keys := buildInt64KeysSlab(SpeedRelations.Prefix, targetIDs)
	pipe := SpeedRelations.client.Pipeline()
	cmds := make([]*goredis.StringCmd, len(targetIDs))
	for i, k := range keys {
		cmds[i] = pipe.HGet(ctx, k, callerField)
	}
	_, _ = pipe.Exec(ctx)

	raws := make([]string, len(targetIDs))
	found := make([]bool, len(targetIDs))
	for i, cmd := range cmds {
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

// BatchHSetRelations écrit en 1 RTT (Pipeline) l'état relationnel L1 `HSET speed_relations:{targetID} {callerID} {state}`
// pour un lot de targetIDs.
var batchHSetRelationsScript = goredis.NewScript(`
local prefix = ARGV[1]
local callerField = ARGV[2]
for i = 3, #ARGV, 2 do
	redis.call('HSET', prefix .. ':' .. ARGV[i], callerField, ARGV[i+1])
end
return 1
`)

func BatchHSetRelations(ctx context.Context, statesByTarget map[int64]int, callerID int64) error {
	if SpeedRelations == nil {
		return ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return err
	}
	if len(statesByTarget) == 0 {
		return nil
	}

	callerField := strconv.FormatInt(callerID, 10)
	if len(statesByTarget) > 1 && !redisgo.IsClusterClient(SpeedRelations.client) {
		args := make([]any, 2+len(statesByTarget)*2)
		args[0] = SpeedRelations.Prefix
		args[1] = callerField
		idx := 2
		for tid, state := range statesByTarget {
			args[idx] = tid
			args[idx+1] = state
			idx += 2
		}
		if err := batchHSetRelationsScript.Run(ctx, SpeedRelations.client, nil, args...).Err(); err == nil {
			return nil
		}
	}

	pipe := SpeedRelations.client.Pipeline()
	for tid, state := range statesByTarget {
		pipe.HSet(ctx, SpeedRelations.KeyInt64(tid), callerField, state)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// HGetBilateralRelations lit en 1 RTT (Pipeline sur CoreClient) les deux sens relationnels L1
// entre callerID et targetID (`targetID->callerID` et `callerID->targetID`).
func HGetBilateralRelations(ctx context.Context, callerID, targetID int64) (viewerToTarget string, okV2T bool, targetToViewer string, okT2V bool, err error) {
	if SpeedRelations == nil {
		return "", false, "", false, ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return "", false, "", false, err
	}

	pipe := SpeedRelations.client.Pipeline()
	v2tCmd := pipe.HGet(ctx, SpeedRelations.KeyInt64(targetID), strconv.FormatInt(callerID, 10))
	t2vCmd := pipe.HGet(ctx, SpeedRelations.KeyInt64(callerID), strconv.FormatInt(targetID, 10))
	_, _ = pipe.Exec(ctx)

	if val, e := v2tCmd.Result(); e == nil {
		viewerToTarget = val
		okV2T = true
	} else if !numan_error.Is(e, goredis.Nil) {
		return "", false, "", false, e
	}

	if val, e := t2vCmd.Result(); e == nil {
		targetToViewer = val
		okT2V = true
	} else if !numan_error.Is(e, goredis.Nil) {
		return "", false, "", false, e
	}

	return viewerToTarget, okV2T, targetToViewer, okT2V, nil
}

// RelationIndexKey construit la clé logique "in:{state}:{userID}" ou "out:{state}:{userID}"
// sans fmt.Sprintf ni allocation intermédiaire sur le heap.
func RelationIndexKey(direction string, state int, userID int64) string {
	var stack [64]byte
	buf := stack[:0]
	buf = append(buf, direction...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(state), 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

func relationIndexFullKey(prefix, direction string, state int, userID int64) string {
	var stack [128]byte
	buf := stack[:0]
	buf = append(buf, prefix...)
	buf = append(buf, ':')
	buf = append(buf, direction...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(state), 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

// UpdateRelationStateResult expose les erreurs individuelles des commandes pipelinées
// afin que la couche cache_service conserve exactement la même sémantique d'erreur/avertissement.
type UpdateRelationStateResult struct {
	HSetErr          error
	ZRemErrs         [5]error
	PrimaryZAddErr   error
	SecondaryZAddErr error
}

// UpdateRelationStatePipeline met à jour en 1 seul RTT (Pipeline CoreClient) la map O(1)
// SpeedRelations et les index temporels ZSET SpeedRelationsIndex (nettoyage défensif des 5 clés
// + insertion dans les clés cibles).
func UpdateRelationStatePipeline(
	ctx context.Context,
	targetID, callerID int64,
	newRelationState int,
	timestampMs int64,
	followState, friendState, blockedState int,
) (UpdateRelationStateResult, error) {
	var res UpdateRelationStateResult
	if SpeedRelations == nil || SpeedRelationsIndex == nil {
		return res, ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return res, err
	}
	if err := SpeedRelationsIndex.checkReady(); err != nil {
		return res, err
	}

	callerIDString := strconv.FormatInt(callerID, 10)
	targetIDString := strconv.FormatInt(targetID, 10)
	prefix := SpeedRelationsIndex.Prefix
	timestampScore := float64(timestampMs)

	followInKey := relationIndexFullKey(prefix, "in", followState, targetID)
	followOutKey := relationIndexFullKey(prefix, "out", followState, callerID)
	friendInKey := relationIndexFullKey(prefix, "in", friendState, targetID)
	friendOutKey := relationIndexFullKey(prefix, "out", friendState, callerID)
	blockedOutKey := relationIndexFullKey(prefix, "out", blockedState, callerID)

	pipe := SpeedRelations.client.Pipeline()
	hsetCmd := pipe.HSet(ctx, SpeedRelations.KeyInt64(targetID), callerIDString, newRelationState)
	zremCmds := [5]*goredis.IntCmd{
		pipe.ZRem(ctx, followInKey, callerIDString),
		pipe.ZRem(ctx, followOutKey, targetIDString),
		pipe.ZRem(ctx, friendInKey, callerIDString),
		pipe.ZRem(ctx, friendOutKey, targetIDString),
		pipe.ZRem(ctx, blockedOutKey, targetIDString),
	}

	var primaryAddCmd *goredis.IntCmd
	var secondaryAddCmd *goredis.IntCmd
	switch newRelationState {
	case followState:
		primaryAddCmd = pipe.ZAdd(ctx, followInKey, goredis.Z{Score: timestampScore, Member: callerIDString})
		secondaryAddCmd = pipe.ZAdd(ctx, followOutKey, goredis.Z{Score: timestampScore, Member: targetIDString})
	case friendState:
		primaryAddCmd = pipe.ZAdd(ctx, friendInKey, goredis.Z{Score: timestampScore, Member: callerIDString})
		secondaryAddCmd = pipe.ZAdd(ctx, friendOutKey, goredis.Z{Score: timestampScore, Member: targetIDString})
	case blockedState:
		primaryAddCmd = pipe.ZAdd(ctx, blockedOutKey, goredis.Z{Score: timestampScore, Member: targetIDString})
	}

	_, _ = pipe.Exec(ctx)

	res.HSetErr = hsetCmd.Err()
	for i, cmd := range zremCmds {
		res.ZRemErrs[i] = cmd.Err()
	}
	if primaryAddCmd != nil {
		res.PrimaryZAddErr = primaryAddCmd.Err()
	}
	if secondaryAddCmd != nil {
		res.SecondaryZAddErr = secondaryAddCmd.Err()
	}
	return res, nil
}

func isNoScriptErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "NOSCRIPT")
}

// ExecSpeedCacheNewMessagePipeline exécute en un seul Pipeline Redis Core (1 RTT) l'ensemble des
// mises à jour L1 d'un nouveau message pour tous les participants :
//   - UserInbox ZAddWithCap (Lua EVALSHA) pour chaque participant
//   - InboxActivity SET pour chaque participant
//   - ConvMembers SET (MsgPack) pour chaque membre mis à jour
func ExecSpeedCacheNewMessagePipeline(
	ctx context.Context,
	convID int64,
	participantIDs []int64,
	messageID int64,
	maxInboxSize int,
	nowMs int64,
	updatedMembers []MemberSpeedCacheWrite,
) error {
	if UserInbox == nil || InboxActivity == nil || ConvMembers == nil {
		return ErrNotInitialized
	}
	if err := UserInbox.checkReady(); err != nil {
		return err
	}
	if len(participantIDs) == 0 && len(updatedMembers) == 0 {
		return nil
	}

	// Sérialiser tous les membres avant d'ouvrir le pipeline pour éviter toute écriture partielle.
	memberBufs := make([]*bytes.Buffer, len(updatedMembers))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range updatedMembers {
		buf, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = buf
	}

	client := UserInbox.client
	ttlSeconds := int64(UserInbox.DefaultTTL.Seconds())
	score := float64(messageID)
	scriptHash := zaddCapCompiled.Hash()
	nowMsStr := strconv.FormatInt(nowMs, 10)

	runPipe := func() error {
		pipe := client.Pipeline()
		for _, pid := range participantIDs {
			pipe.EvalSha(ctx, scriptHash, []string{UserInbox.KeyInt64(pid)}, score, convID, maxInboxSize, ttlSeconds)
			pipe.Set(ctx, InboxActivity.KeyInt64(pid), nowMsStr, InboxActivity.DefaultTTL)
		}
		for i, m := range updatedMembers {
			pipe.Set(ctx, ConvMembers.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), ConvMembers.DefaultTTL)
		}
		_, err := pipe.Exec(ctx)
		return err
	}

	err := runPipe()
	if isNoScriptErr(err) {
		if _, loadErr := zaddCapCompiled.Load(ctx, client).Result(); loadErr != nil {
			return loadErr
		}
		err = runPipe()
	}
	return err
}

// ExecUpdateMemberSpeedCachePipeline regroupe en 1 RTT (Pipeline) la mise à jour L1 Speed Cache
// d'un membre : ConvMembers.Set + ConvParticipants.(SAdd|SRem) + InboxActivity.Set (si actif).
func ExecUpdateMemberSpeedCachePipeline(
	ctx context.Context,
	convID int64,
	userID int64,
	memberData any,
	active bool,
	nowMs int64,
) error {
	if ConvMembers == nil || ConvParticipants == nil || InboxActivity == nil {
		return ErrNotInitialized
	}
	if err := ConvMembers.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(memberData)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(buf)

	pipe := ConvMembers.client.Pipeline()
	pipe.Set(ctx, ConvMembers.KeyCompositeInt64(convID, userID), buf.Bytes(), ConvMembers.DefaultTTL)
	if active {
		pipe.SAdd(ctx, ConvParticipants.KeyInt64(convID), userID)
		pipe.Set(ctx, InboxActivity.KeyInt64(userID), nowMs, InboxActivity.DefaultTTL)
	} else {
		pipe.SRem(ctx, ConvParticipants.KeyInt64(convID), userID)
	}
	_, err = pipe.Exec(ctx)
	return err
}

// ExecRehydrateConversationPipeline écrit en 1 RTT (Pipeline) ConvMeta + N membres (ConvMembers,
// ConvParticipants, et UserInbox si lastMessageID > 0).
func ExecRehydrateConversationPipeline(
	ctx context.Context,
	convID int64,
	convLite any,
	members []MemberSpeedCacheWrite,
	lastMessageID int64,
	maxInboxSize int,
) error {
	if ConvMeta == nil || ConvMembers == nil || ConvParticipants == nil || UserInbox == nil {
		return ErrNotInitialized
	}
	if err := ConvMeta.checkReady(); err != nil {
		return err
	}

	convBuf, err := marshalMsgPackToBuf(convLite)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(convBuf)

	memberBufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = b
	}

	client := ConvMeta.client
	ttlSeconds := int64(UserInbox.DefaultTTL.Seconds())
	scriptHash := zaddCapCompiled.Hash()

	runPipe := func() error {
		pipe := client.Pipeline()
		pipe.Set(ctx, ConvMeta.KeyInt64(convID), convBuf.Bytes(), ConvMeta.DefaultTTL)
		convPartKey := ConvParticipants.KeyInt64(convID)
		for i, m := range members {
			pipe.Set(ctx, ConvMembers.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), ConvMembers.DefaultTTL)
			pipe.SAdd(ctx, convPartKey, m.UserID)
			if lastMessageID > 0 {
				pipe.EvalSha(ctx, scriptHash, []string{UserInbox.KeyInt64(m.UserID)}, float64(lastMessageID), convID, maxInboxSize, ttlSeconds)
			}
		}
		_, err := pipe.Exec(ctx)
		return err
	}

	err = runPipe()
	if lastMessageID > 0 && isNoScriptErr(err) {
		if _, loadErr := zaddCapCompiled.Load(ctx, client).Result(); loadErr != nil {
			return loadErr
		}
		err = runPipe()
	}
	return err
}

// ExecSetConversationAndMembersObjectPipeline écrit en 1 RTT (Pipeline ObjectClient)
// une conversation et 0..N membres dans l'Object Cache L1.
func ExecSetConversationAndMembersObjectPipeline(
	ctx context.Context,
	convID int64,
	convData any,
	members []MemberSpeedCacheWrite,
) error {
	if Conversations == nil || Members == nil {
		return ErrNotInitialized
	}
	if err := Conversations.checkReady(); err != nil {
		return err
	}

	var convBuf *bytes.Buffer
	if convData != nil {
		var err error
		convBuf, err = marshalMsgPackToBuf(convData)
		if err != nil {
			return err
		}
		defer releaseMsgPackBuf(convBuf)
	}

	memberBufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = b
	}

	pipe := Conversations.client.Pipeline()
	if convBuf != nil {
		pipe.Set(ctx, Conversations.KeyInt64(convID), convBuf.Bytes(), Conversations.DefaultTTL)
	}
	for i, m := range members {
		pipe.Set(ctx, Members.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), Members.DefaultTTL)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ExecAddMemberSpeedCachePipeline indexe un nouveau membre dans ConvParticipants + ConvMembers en 1 RTT.
func ExecAddMemberSpeedCachePipeline(ctx context.Context, convID, userID int64, memberData any) error {
	if ConvParticipants == nil || ConvMembers == nil {
		return ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(memberData)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(buf)

	pipe := ConvParticipants.client.Pipeline()
	pipe.SAdd(ctx, ConvParticipants.KeyInt64(convID), userID)
	pipe.Set(ctx, ConvMembers.KeyCompositeInt64(convID, userID), buf.Bytes(), ConvMembers.DefaultTTL)
	_, err = pipe.Exec(ctx)
	return err
}

// ExecAddMembersSpeedCachePipeline indexe un lot de nouveaux membres d'une même conversation
// dans ConvParticipants + ConvMembers en 1 RTT.
func ExecAddMembersSpeedCachePipeline(ctx context.Context, convID int64, members []MemberSpeedCacheWrite) error {
	if ConvParticipants == nil || ConvMembers == nil {
		return ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	if len(members) == 1 {
		return ExecAddMemberSpeedCachePipeline(ctx, convID, members[0].UserID, members[0].Data)
	}

	bufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range bufs {
			releaseMsgPackBuf(b)
		}
	}()
	userIDs := make([]any, len(members))
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		bufs[i] = b
		userIDs[i] = m.UserID
	}

	pipe := ConvParticipants.client.Pipeline()
	pipe.SAdd(ctx, ConvParticipants.KeyInt64(convID), userIDs...)
	for i, m := range members {
		pipe.Set(ctx, ConvMembers.KeyCompositeInt64(convID, m.UserID), bufs[i].Bytes(), ConvMembers.DefaultTTL)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ExecCreateCommunitySpeedCachePipeline regroupe en 1 seul Pipeline CoreClient (1 RTT) toute
// l'indexation L1 lors de la création d'une communauté publique :
//   - ConvMeta.Set
//   - ConvParticipants.SAdd + ConvMembers.Set (pour les 1..2 membres initiaux)
//   - SpeedCommunity.Set + CommunitiesLex.ZAdd
//   - UserPublicComms.SAdd (owner + éventuel créateur)
//   - CommunityRecoRanked.ZAdd
//   - InboxActivity.Set (callerID)
func ExecCreateCommunitySpeedCachePipeline(
	ctx context.Context,
	convID int64,
	convLite any,
	members []MemberSpeedCacheWrite,
	communityLite any,
	lexKey string,
	lexValue string,
	publicCommUserIDs []int64,
	lang string,
	initialScore float64,
	callerID int64,
	nowMs int64,
) error {
	if ConvMeta == nil || ConvMembers == nil || ConvParticipants == nil ||
		SpeedCommunity == nil || CommunitiesLex == nil || InboxActivity == nil {
		return ErrNotInitialized
	}
	if err := ConvMeta.checkReady(); err != nil {
		return err
	}

	convBuf, err := marshalMsgPackToBuf(convLite)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(convBuf)

	commBuf, err := marshalMsgPackToBuf(communityLite)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(commBuf)

	memberBufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = b
	}

	pipe := ConvMeta.client.Pipeline()
	pipe.Set(ctx, ConvMeta.KeyInt64(convID), convBuf.Bytes(), ConvMeta.DefaultTTL)

	convPartKey := ConvParticipants.KeyInt64(convID)
	for i, m := range members {
		pipe.Set(ctx, ConvMembers.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), ConvMembers.DefaultTTL)
		pipe.SAdd(ctx, convPartKey, m.UserID)
	}

	pipe.Set(ctx, SpeedCommunity.KeyInt64(convID), commBuf.Bytes(), SpeedCommunity.DefaultTTL)
	pipe.ZAdd(ctx, CommunitiesLex.Key(lexKey), goredis.Z{Score: 0, Member: lexValue})

	if UserPublicComms != nil && UserPublicComms.IsReady() {
		for _, uid := range publicCommUserIDs {
			if uid > 0 {
				pipe.SAdd(ctx, UserPublicComms.KeyInt64(uid), convID)
			}
		}
	}
	if CommunityRecoRanked != nil && CommunityRecoRanked.IsReady() && lang != "" {
		pipe.ZAdd(ctx, CommunityRecoRanked.Key(lang), goredis.Z{Score: initialScore, Member: strconv.FormatInt(convID, 10)})
	}

	pipe.Set(ctx, InboxActivity.KeyInt64(callerID), nowMs, InboxActivity.DefaultTTL)

	_, err = pipe.Exec(ctx)
	return err
}

// BatchGetMessageReactionsFlat lit en 1 RTT (Pipeline) les compteurs de réactions (HGetAll en slice plate
// [emoji, count, ...]) et la réaction spécifique de callerID (HGet) sans allouer de map[string]string intermédiaire.
func BatchGetMessageReactionsFlat(ctx context.Context, messageIDs []int64, callerID int64) (
	rawPairs [][]string,
	countErrs []error,
	userReactions []string,
	userErrs []error,
	err error,
) {
	if MessageReactionCounts == nil || MessageUserReactions == nil {
		return nil, nil, nil, nil, ErrNotInitialized
	}
	if err := MessageReactionCounts.checkReady(); err != nil {
		return nil, nil, nil, nil, err
	}
	if len(messageIDs) == 0 {
		return nil, nil, nil, nil, nil
	}

	callerField := strconv.FormatInt(callerID, 10)

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA au lieu de 2*N commandes pipelinées.
	if len(messageIDs) > 1 && !redisgo.IsClusterClient(MessageReactionCounts.client) {
		args := make([]any, 3+len(messageIDs))
		args[0] = MessageReactionCounts.Prefix
		args[1] = MessageUserReactions.Prefix
		args[2] = callerField
		for i, msgID := range messageIDs {
			args[3+i] = msgID
		}
		res, errLua := batchGetMsgReactionsScript.Run(ctx, MessageReactionCounts.client, nil, args...).Slice()
		if errLua == nil {
			rawPairs = make([][]string, len(messageIDs))
			countErrs = make([]error, len(messageIDs))
			userReactions = make([]string, len(messageIDs))
			userErrs = make([]error, len(messageIDs))

			for pos := 0; pos+2 < len(res); {
				idx64, okIdx := res[pos].(int64)
				uReact, _ := res[pos+1].(string)
				nPairs64, okCnt := res[pos+2].(int64)
				pos += 3
				if !okIdx || !okCnt || nPairs64 < 0 || pos+int(nPairs64) > len(res) {
					break
				}
				idx := int(idx64)
				nPairs := int(nPairs64)
				if idx >= 0 && idx < len(messageIDs) {
					userReactions[idx] = uReact
					if nPairs > 0 {
						pairs := make([]string, nPairs)
						for k := 0; k < nPairs; k++ {
							pairs[k], _ = res[pos+k].(string)
						}
						rawPairs[idx] = pairs
					}
				}
				pos += nPairs
			}
			return rawPairs, countErrs, userReactions, userErrs, nil
		}
	}

	countKeys := buildInt64KeysSlab(MessageReactionCounts.Prefix, messageIDs)
	userKeys := buildInt64KeysSlab(MessageUserReactions.Prefix, messageIDs)
	pipe := MessageReactionCounts.client.Pipeline()
	countCmds := make([]*goredis.StringSliceCmd, len(messageIDs))
	userCmds := make([]*goredis.StringCmd, len(messageIDs))
	for i := range messageIDs {
		cmd := goredis.NewStringSliceCmd(ctx, "hgetall", countKeys[i])
		_ = pipe.Process(ctx, cmd)
		countCmds[i] = cmd
		userCmds[i] = pipe.HGet(ctx, userKeys[i], callerField)
	}
	_, _ = pipe.Exec(ctx)

	rawPairs = make([][]string, len(messageIDs))
	countErrs = make([]error, len(messageIDs))
	userReactions = make([]string, len(messageIDs))
	userErrs = make([]error, len(messageIDs))

	for i := range messageIDs {
		rawPairs[i], countErrs[i] = countCmds[i].Result()
		val, uErr := userCmds[i].Result()
		if uErr != nil && !numan_error.Is(uErr, goredis.Nil) {
			userErrs[i] = uErr
		} else if uErr == nil {
			userReactions[i] = val
		}
	}
	return rawPairs, countErrs, userReactions, userErrs, nil
}

// BatchGetMessageReactions lit en 1 RTT (Pipeline) les compteurs de réactions (HGetAll)
// et la réaction spécifique de callerID (HGet) pour une liste de messageIDs.
func BatchGetMessageReactions(ctx context.Context, messageIDs []int64, callerID int64) (
	rawCounts []map[string]string,
	countErrs []error,
	userReactions []string,
	userErrs []error,
	err error,
) {
	if MessageReactionCounts == nil || MessageUserReactions == nil {
		return nil, nil, nil, nil, ErrNotInitialized
	}
	if err := MessageReactionCounts.checkReady(); err != nil {
		return nil, nil, nil, nil, err
	}
	if len(messageIDs) == 0 {
		return nil, nil, nil, nil, nil
	}

	callerField := strconv.FormatInt(callerID, 10)
	pipe := MessageReactionCounts.client.Pipeline()
	countCmds := make([]*goredis.MapStringStringCmd, len(messageIDs))
	userCmds := make([]*goredis.StringCmd, len(messageIDs))
	for i, msgID := range messageIDs {
		countCmds[i] = pipe.HGetAll(ctx, MessageReactionCounts.KeyInt64(msgID))
		userCmds[i] = pipe.HGet(ctx, MessageUserReactions.KeyInt64(msgID), callerField)
	}
	_, _ = pipe.Exec(ctx)

	rawCounts = make([]map[string]string, len(messageIDs))
	countErrs = make([]error, len(messageIDs))
	userReactions = make([]string, len(messageIDs))
	userErrs = make([]error, len(messageIDs))

	for i := range messageIDs {
		rawCounts[i], countErrs[i] = countCmds[i].Result()
		val, uErr := userCmds[i].Result()
		if uErr != nil && !numan_error.Is(uErr, goredis.Nil) {
			userErrs[i] = uErr
		} else if uErr == nil {
			userReactions[i] = val
		}
	}
	return rawCounts, countErrs, userReactions, userErrs, nil
}

// BatchGetMemberAndConversation lit en 1 RTT (Pipeline) le membre (ConvMembers) et la conversation
// (Conversations) depuis le cache L1 Redis.
func BatchGetMemberAndConversation(ctx context.Context, convID, userID int64) (
	memberRaw string,
	memberFound bool,
	convRaw string,
	convFound bool,
	err error,
) {
	if Members == nil || Conversations == nil {
		return "", false, "", false, ErrNotInitialized
	}
	if err := Members.checkReady(); err != nil {
		return "", false, "", false, err
	}
	if err := Conversations.checkReady(); err != nil {
		return "", false, "", false, err
	}

	pipe := Members.client.Pipeline()
	memberCmd := pipe.Get(ctx, Members.KeyCompositeInt64(convID, userID))
	convCmd := pipe.Get(ctx, Conversations.KeyInt64(convID))
	_, _ = pipe.Exec(ctx)

	if val, mErr := memberCmd.Result(); mErr == nil {
		memberRaw = val
		memberFound = true
	} else if !numan_error.Is(mErr, goredis.Nil) {
		return "", false, "", false, mErr
	}

	if val, cErr := convCmd.Result(); cErr == nil {
		convRaw = val
		convFound = true
	} else if !numan_error.Is(cErr, goredis.Nil) {
		return memberRaw, memberFound, "", false, cErr
	}

	return memberRaw, memberFound, convRaw, convFound, nil
}

// ExecRemoveMemberSpeedCachePipeline retire un membre de ConvParticipants, supprime son entrée
// ConvMembers, retire la conversation de son UserInbox et met à jour InboxActivity en 1 RTT.
func ExecRemoveMemberSpeedCachePipeline(ctx context.Context, convID, userID, nowMs int64) error {
	if ConvParticipants == nil || ConvMembers == nil || UserInbox == nil || InboxActivity == nil {
		return ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return err
	}
	pipe := ConvParticipants.client.Pipeline()
	pipe.SRem(ctx, ConvParticipants.KeyInt64(convID), userID)
	pipe.Del(ctx, ConvMembers.KeyCompositeInt64(convID, userID))
	pipe.ZRem(ctx, UserInbox.KeyInt64(userID), convID)
	pipe.Set(ctx, InboxActivity.KeyInt64(userID), nowMs, InboxActivity.DefaultTTL)
	_, err := pipe.Exec(ctx)
	return err
}
