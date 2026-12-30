package redis

import (
	"bytes"
	"context"
	"strconv"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// ConvAvatarCoreData regroupe les données L1 Tier 1 Core (ConvParticipants + ConvMembers)
// nécessaires à l'enrichissement DM (interlocuteur) et au calcul des avatars d'une conversation.
type ConvAvatarCoreData struct {
	DMOtherUserID       int64    // Premier participant valide != callerID pour un MP (0 si absent)
	DirectAvatarUserIDs []int64  // Cas A (MP 2 membres: [other]) ou Cas D (Groupe 2 membres: [p0, p1])
	RawConvMembers      []string // Cas B/C (Groupes/Communautés >=3 ou 1 non-appelant): payloads MsgPack trouvés
}

type convMemberPair struct {
	convSlot int
	convID   int64
	userID   int64
}

// buildCompositePairsKeysSlab construit un lot de clés "prefix:a:b" en 1 seule allocation []byte + 1 slice []string.
func buildCompositePairsKeysSlab(prefix string, pairs []convMemberPair) []string {
	if len(pairs) == 0 {
		return nil
	}
	buf := make([]byte, 0, len(pairs)*(len(prefix)+36))
	ends := make([]int, len(pairs))
	for i, p := range pairs {
		buf = append(buf, prefix...)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, p.convID, 10)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, p.userID, 10)
		ends[i] = len(buf)
	}
	slab := unsafe.String(unsafe.SliceData(buf), len(buf))
	keys := make([]string, len(pairs))
	start := 0
	for i, end := range ends {
		keys[i] = slab[start:end]
		start = end
	}
	return keys
}

// buildMembersAndConvsKeysSlab construit en 1 seule allocation []byte les 2*N clés
// [Members(convID_i, callerID)... , Conversations(convID_i)...] pour un MGET unique sur ObjectClient.
func buildMembersAndConvsKeysSlab(memberPrefix, convPrefix string, convIDs []int64, callerID int64) []string {
	n := len(convIDs)
	if n == 0 {
		return nil
	}
	var callerStack [24]byte
	callerBytes := strconv.AppendInt(callerStack[:0], callerID, 10)

	estBytes := n * (len(memberPrefix) + len(convPrefix) + len(callerBytes) + 42)
	buf := make([]byte, 0, estBytes)
	ends := make([]int, 2*n)

	for i, cid := range convIDs {
		buf = append(buf, memberPrefix...)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, cid, 10)
		buf = append(buf, ':')
		buf = append(buf, callerBytes...)
		ends[i] = len(buf)
	}
	for i, cid := range convIDs {
		buf = append(buf, convPrefix...)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, cid, 10)
		ends[n+i] = len(buf)
	}

	slab := unsafe.String(unsafe.SliceData(buf), len(buf))
	keys := make([]string, 2*n)
	start := 0
	for i, end := range ends {
		keys[i] = slab[start:end]
		start = end
	}
	return keys
}

// BatchGetMembersAndConversationsL1 lit en 1 RTT (MGET Standalone/Sentinel ou Pipeline Cluster sur Tier 2 ObjectClient)
// l'ensemble des payloads Member(convID, callerID) et Conversation(convID) pour un lot de conversations.
func BatchGetMembersAndConversationsL1(ctx context.Context, convIDs []int64, callerID int64) (
	memberRaws []string,
	memberFound []bool,
	convRaws []string,
	convFound []bool,
	err error,
) {
	if Members == nil || Conversations == nil {
		return nil, nil, nil, nil, ErrNotInitialized
	}
	if err := Members.checkReady(); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := Conversations.checkReady(); err != nil {
		return nil, nil, nil, nil, err
	}
	n := len(convIDs)
	if n == 0 {
		return nil, nil, nil, nil, nil
	}

	memberRaws = make([]string, n)
	memberFound = make([]bool, n)
	convRaws = make([]string, n)
	convFound = make([]bool, n)

	// Fast-path : Members et Conversations appartiennent tous deux à Tier 2 ObjectClient.
	if Members.client == Conversations.client {
		keys := buildMembersAndConvsKeysSlab(Members.Prefix, Conversations.Prefix, convIDs, callerID)
		vals, errMGet := mgetKeysClusterSafe(ctx, Members.client, keys)
		if errMGet != nil {
			return nil, nil, nil, nil, errMGet
		}
		for i := 0; i < n; i++ {
			if v := vals[i]; v != nil {
				switch s := v.(type) {
				case string:
					memberRaws[i] = s
					memberFound[i] = true
				case []byte:
					memberRaws[i] = string(s)
					memberFound[i] = true
				}
			}
			if v := vals[n+i]; v != nil {
				switch s := v.(type) {
				case string:
					convRaws[i] = s
					convFound[i] = true
				case []byte:
					convRaws[i] = string(s)
					convFound[i] = true
				}
			}
		}
		return memberRaws, memberFound, convRaws, convFound, nil
	}

	// Repli sécurisé si deux clients distincts étaient injectés dans un test personnalisé.
	memberKeys := make([]string, n)
	for i, cid := range convIDs {
		memberKeys[i] = Members.KeyCompositeInt64(cid, callerID)
	}
	mVals, errM := mgetKeysClusterSafe(ctx, Members.client, memberKeys)
	if errM != nil {
		return nil, nil, nil, nil, errM
	}
	for i, v := range mVals {
		if v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			memberRaws[i] = s
			memberFound[i] = true
		case []byte:
			memberRaws[i] = string(s)
			memberFound[i] = true
		}
	}

	convKeys := buildInt64KeysSlab(Conversations.Prefix, convIDs)
	cVals, errC := mgetKeysClusterSafe(ctx, Conversations.client, convKeys)
	if errC != nil {
		return nil, nil, nil, nil, errC
	}
	for i, v := range cVals {
		if v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			convRaws[i] = s
			convFound[i] = true
		case []byte:
			convRaws[i] = string(s)
			convFound[i] = true
		}
	}
	return memberRaws, memberFound, convRaws, convFound, nil
}

// ConversationObjectWrite décrit une écriture Conversation dans un pipeline ObjectClient.
type ConversationObjectWrite struct {
	ConversationID int64
	Data           any
}

// ExecSetConversationsAndMembersObjectPipeline écrit en 1 RTT (Pipeline Tier 2 ObjectClient)
// un lot de conversations et un lot de membres dans l'Object Cache L1.
func ExecSetConversationsAndMembersObjectPipeline(
	ctx context.Context,
	convs []ConversationObjectWrite,
	members []MemberSpeedCacheWrite,
) error {
	if len(convs) == 0 && len(members) == 0 {
		return nil
	}
	if Conversations == nil || Members == nil {
		return ErrNotInitialized
	}
	if err := Conversations.checkReady(); err != nil {
		return err
	}
	if err := Members.checkReady(); err != nil {
		return err
	}

	if len(convs) == 1 && len(members) == 0 {
		return Conversations.SetObjectInt64(ctx, convs[0].ConversationID, convs[0].Data)
	}
	if len(convs) == 0 && len(members) == 1 {
		return Members.SetObjectCompositeInt64(ctx, members[0].ConversationID, members[0].UserID, members[0].Data)
	}

	convBufs := make([]*bytes.Buffer, len(convs))
	defer func() {
		for _, b := range convBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, c := range convs {
		b, err := marshalMsgPackToBuf(c.Data)
		if err != nil {
			return err
		}
		convBufs[i] = b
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

	if Conversations.client == Members.client {
		pipe := Conversations.client.Pipeline()
		for i, c := range convs {
			pipe.Set(ctx, Conversations.KeyInt64(c.ConversationID), convBufs[i].Bytes(), Conversations.DefaultTTL)
		}
		for i, m := range members {
			pipe.Set(ctx, Members.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), Members.DefaultTTL)
		}
		_, err := pipe.Exec(ctx)
		return err
	}

	if len(convs) > 0 {
		pipeC := Conversations.client.Pipeline()
		for i, c := range convs {
			pipeC.Set(ctx, Conversations.KeyInt64(c.ConversationID), convBufs[i].Bytes(), Conversations.DefaultTTL)
		}
		if _, err := pipeC.Exec(ctx); err != nil {
			return err
		}
	}
	if len(members) > 0 {
		pipeM := Members.client.Pipeline()
		for i, m := range members {
			pipeM.Set(ctx, Members.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), Members.DefaultTTL)
		}
		if _, err := pipeM.Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// batchGetConvAvatarsCoreScript résout en 1 seul RTT sur Tier 1 Core (Standalone/Sentinel)
// les participants (ConvParticipants) et, uniquement si requis pour le tri d'avatars (Cas B/C),
// les entrées ConvMembers trouvées — sans transférer ni allouer les clés absentes ou les groupes
// dont le seul participant est callerID.
var batchGetConvAvatarsCoreScript = goredis.NewScript(`
local partPrefix = ARGV[1]
local memPrefix = ARGV[2]
local callerStr = ARGV[3]
local out = {}
local idx = 0
for i = 4, #ARGV, 2 do
	local cid = ARGV[i]
	local ctype = tonumber(ARGV[i+1])
	local rawParts = redis.call('SMEMBERS', partPrefix .. ':' .. cid)
	if #rawParts > 0 then
		local parts = {}
		local dmOther = ''
		for j = 1, #rawParts do
			local s = rawParts[j]
			if string.match(s, '^%-?%d+$') then
				parts[#parts+1] = s
				if ctype == 0 and dmOther == '' and s ~= callerStr and s ~= '0' then
					dmOther = s
				end
			end
		end
		local pCount = #parts
		if pCount > 0 then
			if ctype == 0 and pCount == 2 then
				local other = ''
				for j = 1, 2 do
					if parts[j] ~= callerStr then
						other = parts[j]
						break
					end
				end
				if dmOther ~= '' or other ~= '' then
					out[#out+1] = idx
					out[#out+1] = 1
					out[#out+1] = dmOther
					if other ~= '' then
						out[#out+1] = 1
						out[#out+1] = other
					else
						out[#out+1] = 0
					end
				end
			elseif ctype > 0 and pCount == 2 then
				out[#out+1] = idx
				out[#out+1] = 1
				out[#out+1] = ''
				out[#out+1] = 2
				out[#out+1] = parts[1]
				out[#out+1] = parts[2]
			elseif pCount == 1 and parts[1] == callerStr then
				-- Lossless skip: le seul participant est callerID -> aucun avatar possible ni interlocuteur DM
			else
				local keyBase = memPrefix .. ':' .. cid .. ':'
				local foundBlobs = {}
				for s = 1, pCount, 500 do
					local e = s + 499
					if e > pCount then e = pCount end
					local keys = {}
					for k = s, e do
						keys[#keys+1] = keyBase .. parts[k]
					end
					local vals = redis.call('MGET', unpack(keys))
					for k = 1, #vals do
						local v = vals[k]
						if v ~= false and v ~= nil then
							foundBlobs[#foundBlobs+1] = v
						end
					end
				end
				if dmOther ~= '' or #foundBlobs > 0 then
					out[#out+1] = idx
					out[#out+1] = 2
					out[#out+1] = dmOther
					out[#out+1] = #foundBlobs
					for k = 1, #foundBlobs do
						out[#out+1] = foundBlobs[k]
					end
				end
			end
		end
	end
	idx = idx + 1
end
return out
`)

// BatchGetConvAvatarsCoreData lit en lot sur Tier 1 Core (1 seul RTT EVALSHA en Standalone/Sentinel,
// ou 2 RTTs pipelinés Cluster-safe en mode Cluster) les participants et membres SpeedCache nécessaires
// à l'enrichissement DM et au calcul d'avatars pour un lot de conversations.
func BatchGetConvAvatarsCoreData(ctx context.Context, convIDs []int64, convTypes []int, callerID int64) ([]ConvAvatarCoreData, error) {
	if ConvParticipants == nil || ConvMembers == nil {
		return nil, ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return nil, err
	}
	if err := ConvMembers.checkReady(); err != nil {
		return nil, err
	}
	n := len(convIDs)
	if n == 0 {
		return nil, nil
	}

	out := make([]ConvAvatarCoreData, n)
	callerStr := strconv.FormatInt(callerID, 10)

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA sur CoreClient.
	if ConvParticipants.client == ConvMembers.client && !redisgo.IsClusterClient(ConvParticipants.client) {
		args := make([]any, 3+2*n)
		args[0] = ConvParticipants.Prefix
		args[1] = ConvMembers.Prefix
		args[2] = callerStr
		for i := 0; i < n; i++ {
			args[3+2*i] = convIDs[i]
			args[3+2*i+1] = convTypes[i]
		}
		res, errLua := batchGetConvAvatarsCoreScript.Run(ctx, ConvParticipants.client, nil, args...).Slice()
		if errLua == nil {
			for pos := 0; pos+3 < len(res); {
				slot64, okSlot := res[pos].(int64)
				tag64, okTag := res[pos+1].(int64)
				dmOtherStr, _ := res[pos+2].(string)
				count64, okCnt := res[pos+3].(int64)
				pos += 4
				if !okSlot || !okTag || !okCnt || count64 < 0 || pos+int(count64) > len(res) {
					break
				}
				slot := int(slot64)
				cnt := int(count64)
				if slot >= 0 && slot < n {
					if dmOtherStr != "" {
						if parsed, errP := strconv.ParseInt(dmOtherStr, 10, 64); errP == nil && parsed != 0 {
							out[slot].DMOtherUserID = parsed
						}
					}
					if tag64 == 1 && cnt > 0 {
						ids := make([]int64, 0, cnt)
						for k := 0; k < cnt; k++ {
							if s, ok := res[pos+k].(string); ok {
								if parsed, errP := strconv.ParseInt(s, 10, 64); errP == nil {
									ids = append(ids, parsed)
								}
							}
						}
						out[slot].DirectAvatarUserIDs = ids
					} else if tag64 == 2 && cnt > 0 {
						blobs := make([]string, 0, cnt)
						for k := 0; k < cnt; k++ {
							if s, ok := res[pos+k].(string); ok {
								blobs = append(blobs, s)
							}
						}
						out[slot].RawConvMembers = blobs
					}
				}
				pos += cnt
			}
			return out, nil
		}
	}

	// Repli Cluster-safe : RTT 1 = Pipeline SMEMBERS, RTT 2 = MGET/Pipeline ConvMembers sur slab unique.
	slotByConvID := make(map[int64]int, n)
	for i, cid := range convIDs {
		slotByConvID[cid] = i
	}

	var pairs []convMemberPair
	errParts := ConvParticipants.ForEachSMembersBatch(ctx, convIDs, func(cid int64, rawMembers []string) {
		slot, ok := slotByConvID[cid]
		if !ok || len(rawMembers) == 0 {
			return
		}
		ctype := convTypes[slot]
		partIDs := make([]int64, 0, len(rawMembers))
		for _, s := range rawMembers {
			parsed, errP := strconv.ParseInt(s, 10, 64)
			if errP != nil {
				continue
			}
			partIDs = append(partIDs, parsed)
			if ctype == 0 && out[slot].DMOtherUserID == 0 && parsed != callerID && parsed != 0 {
				out[slot].DMOtherUserID = parsed
			}
		}
		if len(partIDs) == 0 {
			return
		}
		if ctype == 0 && len(partIDs) == 2 {
			for _, pid := range partIDs {
				if pid != callerID {
					out[slot].DirectAvatarUserIDs = []int64{pid}
					break
				}
			}
			return
		}
		if ctype > 0 && len(partIDs) == 2 {
			out[slot].DirectAvatarUserIDs = partIDs
			return
		}
		if len(partIDs) == 1 && partIDs[0] == callerID {
			// Lossless skip : aucun avatar possible ni interlocuteur DM.
			return
		}
		for _, pid := range partIDs {
			pairs = append(pairs, convMemberPair{
				convSlot: slot,
				convID:   cid,
				userID:   pid,
			})
		}
	})
	if errParts != nil && !numan_error.Is(errParts, goredis.Nil) {
		return nil, errParts
	}

	if len(pairs) == 0 {
		return out, nil
	}

	keys := buildCompositePairsKeysSlab(ConvMembers.Prefix, pairs)
	vals, errMGet := mgetKeysClusterSafe(ctx, ConvMembers.client, keys)
	if errMGet != nil {
		return nil, errMGet
	}
	for i, v := range vals {
		if v == nil {
			continue
		}
		slot := pairs[i].convSlot
		switch s := v.(type) {
		case string:
			out[slot].RawConvMembers = append(out[slot].RawConvMembers, s)
		case []byte:
			out[slot].RawConvMembers = append(out[slot].RawConvMembers, string(s))
		}
	}

	return out, nil
}
