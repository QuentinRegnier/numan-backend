package cache_service

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

const communityRecoLocalCacheTTL = 2 * time.Second

type communityRecoRankedCacheEntry struct {
	clientID uintptr
	expires  int64 // UnixNano
	data     []RankedCommunityEntry
}

type communityRecoPinsCacheEntry struct {
	clientID uintptr
	expires  int64 // UnixNano
	data     map[int]int64
}

var communityRecoLocalCache struct {
	mu     sync.RWMutex
	ranked map[string]communityRecoRankedCacheEntry
	pins   map[string]communityRecoPinsCacheEntry
}

// InvalidateCommunityRecoLocalCache purge le micro-cache L0 in-process pour une langue (ou toutes si lang == "").
func InvalidateCommunityRecoLocalCache(lang string) {
	communityRecoLocalCache.mu.Lock()
	defer communityRecoLocalCache.mu.Unlock()
	if lang == "" {
		communityRecoLocalCache.ranked = nil
		communityRecoLocalCache.pins = nil
		return
	}
	if communityRecoLocalCache.ranked != nil {
		delete(communityRecoLocalCache.ranked, lang)
	}
	if communityRecoLocalCache.pins != nil {
		delete(communityRecoLocalCache.pins, lang)
	}
}

func invalidateCommunityRecoPinsLocalCache(lang string) {
	communityRecoLocalCache.mu.Lock()
	if communityRecoLocalCache.pins != nil {
		delete(communityRecoLocalCache.pins, lang)
	}
	communityRecoLocalCache.mu.Unlock()
}

func invalidateCommunityRecoRankedLocalCache(lang string) {
	communityRecoLocalCache.mu.Lock()
	if communityRecoLocalCache.ranked != nil {
		delete(communityRecoLocalCache.ranked, lang)
	}
	communityRecoLocalCache.mu.Unlock()
}

func getCommunityRecoLocalPhase1(lang string) ([]RankedCommunityEntry, bool, map[int]int64, bool) {
	clientID := redis.CoreClientIdentity()
	if clientID == 0 || lang == "" {
		return nil, false, nil, false
	}
	now := time.Now().UnixNano()
	communityRecoLocalCache.mu.RLock()
	defer communityRecoLocalCache.mu.RUnlock()

	var ranked []RankedCommunityEntry
	var rankedOK bool
	if e, ok := communityRecoLocalCache.ranked[lang]; ok && e.clientID == clientID && e.expires > now {
		ranked = e.data
		rankedOK = true
	}

	var pins map[int]int64
	var pinsOK bool
	if e, ok := communityRecoLocalCache.pins[lang]; ok && e.clientID == clientID && e.expires > now {
		pins = e.data
		pinsOK = true
	}

	return ranked, rankedOK, pins, pinsOK
}

func setCommunityRecoLocalPhase1(lang string, ranked []RankedCommunityEntry, saveRanked bool, pins map[int]int64, savePins bool) {
	clientID := redis.CoreClientIdentity()
	if clientID == 0 || lang == "" || (!saveRanked && !savePins) {
		return
	}
	exp := time.Now().Add(communityRecoLocalCacheTTL).UnixNano()
	communityRecoLocalCache.mu.Lock()
	defer communityRecoLocalCache.mu.Unlock()

	if saveRanked {
		if communityRecoLocalCache.ranked == nil {
			communityRecoLocalCache.ranked = make(map[string]communityRecoRankedCacheEntry, 16)
		}
		communityRecoLocalCache.ranked[lang] = communityRecoRankedCacheEntry{
			clientID: clientID,
			expires:  exp,
			data:     ranked,
		}
	}
	if savePins {
		if communityRecoLocalCache.pins == nil {
			communityRecoLocalCache.pins = make(map[string]communityRecoPinsCacheEntry, 16)
		}
		communityRecoLocalCache.pins[lang] = communityRecoPinsCacheEntry{
			clientID: clientID,
			expires:  exp,
			data:     pins,
		}
	}
}

// RankedCommunityEntry représente une entrée précalculée du ZSET
// community:reco:ranked:{lang}.
type RankedCommunityEntry struct {
	ConversationID int64
	Score          float64
}

// ============================================================================
// 1. UTILITAIRES DE CLÉS & DATES UTC
// ============================================================================

// CommunityRecoDateBucket formate un instant en bucket journalier UTC (YYYY-MM-DD).
func CommunityRecoDateBucket(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

// CommunityRecoTrailingDates retourne les `days` derniers buckets UTC (aujourd'hui inclus).
func CommunityRecoTrailingDates(now time.Time, days int) []string {
	if days <= 0 {
		days = 7
	}
	base := now.UTC()
	dates := make([]string, days)
	for i := 0; i < days; i++ {
		dates[i] = base.AddDate(0, 0, -i).Format("2006-01-02")
	}
	return dates
}

// CommunityRecoAuthorsKey construit l'identifiant composite "{conv_id}:{YYYY-MM-DD}"
// pour la collection HyperLogLog CommunityRecoAuthors.
func CommunityRecoAuthorsKey(conversationID int64, dateBucket string) string {
	return fmt.Sprintf("%d:%s", conversationID, dateBucket)
}

func isCommunityRecoCacheReady() bool {
	return redis.IsReady() &&
		redis.CommunityRecoRanked != nil &&
		redis.CommunityRecoPins != nil &&
		redis.CommunityRecoMsgCount != nil &&
		redis.CommunityRecoAuthors != nil &&
		redis.CommunityRecoGrowth != nil &&
		redis.UserPublicComms != nil
}

// ============================================================================
// 2. TÉLÉMÉTRIE TEMPS RÉEL (HOOKS MESSAGES & ADHÉSIONS)
// ============================================================================

// RecordCommunityMessageActivity incrémente le compteur journalier de messages et
// enregistre l'auteur dans le HyperLogLog journalier en un seul Pipeline Redis.
func RecordCommunityMessageActivity(ctx context.Context, conversationID int64, senderID int64) error {
	return RecordCommunityMessageActivityAt(ctx, conversationID, senderID, domain.NowTime())
}

// RecordCommunityMessageActivityAt enregistre l'activité message pour un instant UTC explicite.
func RecordCommunityMessageActivityAt(ctx context.Context, conversationID int64, senderID int64, at time.Time) error {
	if conversationID <= 0 || senderID <= 0 {
		return nil
	}
	if !isCommunityRecoCacheReady() {
		return nil
	}

	dateBucket := CommunityRecoDateBucket(at)
	ttl := variables.CommunityRecoTelemetryTTL

	if err := redis.RecordCommunityMessageActivityPipeline(
		ctx,
		redis.CommunityRecoMsgCount,
		redis.CommunityRecoAuthors,
		dateBucket,
		CommunityRecoAuthorsKey(conversationID, dateBucket),
		strconv.FormatInt(conversationID, 10),
		strconv.FormatInt(senderID, 10),
		ttl,
	); err != nil {
		return err
	}
	return nil
}

// RecordCommunityMemberJoin incrémente le compteur journalier de croissance
// d'une communauté publique dans community:reco:growth:{YYYY-MM-DD}.
func RecordCommunityMemberJoin(ctx context.Context, conversationID int64) error {
	return RecordCommunityMemberJoinAt(ctx, conversationID, domain.NowTime())
}

// RecordCommunityMemberJoinAt enregistre la croissance pour un instant UTC explicite.
func RecordCommunityMemberJoinAt(ctx context.Context, conversationID int64, at time.Time) error {
	if conversationID <= 0 {
		return nil
	}
	if !isCommunityRecoCacheReady() {
		return nil
	}

	dateBucket := CommunityRecoDateBucket(at)
	ttl := variables.CommunityRecoTelemetryTTL

	if _, err := redis.CommunityRecoGrowth.HIncrByWithExpireNX(
		ctx,
		dateBucket,
		strconv.FormatInt(conversationID, 10),
		1,
		ttl,
	); err != nil {
		return err
	}
	return nil
}

// ============================================================================
// 3. INDEX DES COMMUNAUTÉS PUBLIQUES PAR UTILISATEUR (user:public_comms:{uid})
// ============================================================================

// AddUserPublicCommunity ajoute une communauté publique au SET de l'utilisateur
// et retourne true uniquement si l'adhésion n'y figurait pas déjà (idempotence).
func AddUserPublicCommunity(ctx context.Context, userID int64, conversationID int64) (bool, error) {
	if userID <= 0 || conversationID <= 0 || !isCommunityRecoCacheReady() {
		return false, nil
	}
	added, err := redis.UserPublicComms.SAddCount(ctx, userID, conversationID)
	if err != nil {
		return false, err
	}
	return added > 0, nil
}

// AddUserPublicCommunitiesBatch indexe un lot d'adhésions (userID -> convIDs) en un seul Pipeline.
func AddUserPublicCommunitiesBatch(ctx context.Context, memberships map[int64][]int64) error {
	if len(memberships) == 0 || !isCommunityRecoCacheReady() {
		return nil
	}
	return redis.UserPublicComms.SAddBatch(ctx, memberships)
}

// RemoveUserPublicCommunity retire une communauté publique du SET d'un utilisateur.
func RemoveUserPublicCommunity(ctx context.Context, userID int64, conversationID int64) error {
	if userID <= 0 || conversationID <= 0 || !isCommunityRecoCacheReady() {
		return nil
	}
	return redis.UserPublicComms.SRem(ctx, userID, conversationID)
}

// GetUserPublicCommunities récupère les identifiants des communautés publiques d'un utilisateur.
func GetUserPublicCommunities(ctx context.Context, userID int64) ([]int64, error) {
	if userID <= 0 || !isCommunityRecoCacheReady() {
		return []int64{}, nil
	}
	raw, err := redis.UserPublicComms.SMembers(ctx, userID)
	if err != nil {
		return nil, err
	}
	return pkg.ParseInt64List(raw), nil
}

// parseDirectFriendIDs fusionne, déduplique et borne à capLimit les listes in/out d'amis directs.
// Évite toute allocation lorsque les deux listes sont vides, et évite la map `seen` si une seule liste est non vide
// (les membres d'un même ZSET Redis étant déjà garantis uniques).
func parseDirectFriendIDs(userID int64, capLimit int, listA, listB []string) []int64 {
	rawTotal := len(listA) + len(listB)
	if rawTotal == 0 || capLimit <= 0 {
		return []int64{}
	}
	allocCap := rawTotal
	if allocCap > capLimit {
		allocCap = capLimit
	}
	friends := make([]int64, 0, allocCap)

	// Fast-path : si une seule liste est peuplée, pas de doublons inter-listes possibles.
	if len(listA) == 0 || len(listB) == 0 {
		src := listA
		if len(src) == 0 {
			src = listB
		}
		for _, s := range src {
			if len(friends) >= capLimit {
				break
			}
			id := pkg.ParseInt64(s)
			if id <= 0 || id == userID {
				continue
			}
			friends = append(friends, id)
		}
		return friends
	}

	seen := make(map[int64]struct{}, allocCap)
	appendList := func(raw []string) {
		for _, s := range raw {
			if len(friends) >= capLimit {
				return
			}
			id := pkg.ParseInt64(s)
			if id <= 0 || id == userID {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			friends = append(friends, id)
		}
	}

	appendList(listA)
	if len(friends) < capLimit {
		appendList(listB)
	}
	return friends
}

func formatRelationIndexSuffix(dir string, state int, userID int64) string {
	var stack [48]byte
	buf := stack[:0]
	buf = append(buf, dir...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(state), 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

// GetDirectFriendIDsCapped récupère les amis directs (degré 1) de l'utilisateur
// depuis SpeedRelationsIndex (in:2 et out:2) en un seul Pipeline Redis, borné à capLimit.
func GetDirectFriendIDsCapped(ctx context.Context, userID int64, capLimit int) ([]int64, error) {
	if userID <= 0 || !redis.IsReady() || redis.SpeedRelationsIndex == nil {
		return []int64{}, nil
	}
	if capLimit <= 0 {
		capLimit = variables.CommunityRecoFriendEvalCap
	}
	if capLimit <= 0 {
		return []int64{}, nil
	}

	ids := []any{
		formatRelationIndexSuffix("in", variables.RelationStateFriend, userID),
		formatRelationIndexSuffix("out", variables.RelationStateFriend, userID),
	}
	lists, err := redis.SpeedRelationsIndex.ZRevRangeBatch(ctx, ids, 0, int64(capLimit-1))
	if err != nil {
		return nil, err
	}

	var listA, listB []string
	if len(lists) > 0 {
		listA = lists[0]
	}
	if len(lists) > 1 {
		listB = lists[1]
	}
	return parseDirectFriendIDs(userID, capLimit, listA, listB), nil
}

// CommunityRecoPhase1Data regroupe les données décodées de la phase 1 (1 seul RTT Redis Core).
type CommunityRecoPhase1Data struct {
	Ranked     []RankedCommunityEntry
	Pins       map[int]int64
	PinsErr    error
	FriendIDs  []int64
	FriendsErr error
}

// GetCommunityRecoPhase1 charge le classement global, les épinglages administratifs et les amis directs.
// Utilise le micro-cache L0 in-process (TTL 2s) pour ranked & pins : en cas de hit, ne requête Redis que
// pour les amis directs (1 RTT minimal ou 0 RTT si userID <= 0) ; en cas de miss, exécute tout en 1 RTT Pipeline.
func GetCommunityRecoPhase1(ctx context.Context, lang string, userID int64, friendCap int) (CommunityRecoPhase1Data, error) {
	if !isCommunityRecoCacheReady() {
		return CommunityRecoPhase1Data{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le cache de recommandation de communautés est indisponible.",
			numan_error.New("community reco redis collections not initialized"),
		)
	}
	if friendCap <= 0 {
		friendCap = variables.CommunityRecoFriendEvalCap
	}

	if cachedRanked, rankedOK, cachedPins, pinsOK := getCommunityRecoLocalPhase1(lang); rankedOK && pinsOK {
		var friendIDs []int64
		var friendsErr error
		if userID > 0 && friendCap > 0 {
			friendIDs, friendsErr = GetDirectFriendIDsCapped(ctx, userID, friendCap)
		}
		return CommunityRecoPhase1Data{
			Ranked:     cachedRanked,
			Pins:       cachedPins,
			FriendIDs:  friendIDs,
			FriendsErr: friendsErr,
		}, nil
	}

	raw, err := redis.FetchCommunityRecoPhase1(ctx, lang, userID, variables.RelationStateFriend, friendCap)
	if err != nil {
		return CommunityRecoPhase1Data{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le cache de recommandation de communautés est indisponible.",
			err,
		)
	}
	if raw.RankedErr != nil {
		return CommunityRecoPhase1Data{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire le classement des communautés depuis le cache.",
			raw.RankedErr,
		)
	}

	ranked := make([]RankedCommunityEntry, 0, len(raw.Ranked))
	for _, z := range raw.Ranked {
		var convID int64
		switch v := z.Member.(type) {
		case string:
			convID = pkg.ParseInt64(v)
		default:
			convID = pkg.ParseInt64(fmt.Sprintf("%v", v))
		}
		if convID <= 0 {
			continue
		}
		ranked = append(ranked, RankedCommunityEntry{
			ConversationID: convID,
			Score:          z.Score,
		})
	}

	var pins map[int]int64
	if raw.PinsErr == nil && len(raw.Pins) > 0 {
		pins = make(map[int]int64, len(raw.Pins))
		for slotStr, convStr := range raw.Pins {
			slot, errSlot := strconv.Atoi(slotStr)
			convID := pkg.ParseInt64(convStr)
			if errSlot != nil || slot <= 0 || convID <= 0 {
				continue
			}
			pins[slot] = convID
		}
	}

	setCommunityRecoLocalPhase1(lang, ranked, true, pins, raw.PinsErr == nil)

	var friendIDs []int64
	if raw.HasFriendsQ && raw.FriendsErr == nil {
		friendIDs = parseDirectFriendIDs(userID, friendCap, raw.FriendsIn, raw.FriendsOut)
	}

	return CommunityRecoPhase1Data{
		Ranked:     ranked,
		Pins:       pins,
		PinsErr:    raw.PinsErr,
		FriendIDs:  friendIDs,
		FriendsErr: raw.FriendsErr,
	}, nil
}

// CommunityRecoPageHydrationData regroupe ConvMeta + compteurs de membres hydratés en 1 seul RTT Redis Core.
type CommunityRecoPageHydrationData struct {
	Metas           map[int64]lite_models.ConvLiteRequest
	MissingMetaIDs  []int64
	MetaErr         error
	MemberCounts    map[int64]int
	MemberCountsErr error
}

// GetCommunityRecoPageHydration hydrate en un seul Pipeline Redis Core (1 RTT) les ConvMeta
// et les compteurs de membres (SpeedCommunity avec repli immédiat sur SCARD ConvParticipants).
func GetCommunityRecoPageHydration(ctx context.Context, conversationIDs []int64) (CommunityRecoPageHydrationData, error) {
	n := len(conversationIDs)
	out := CommunityRecoPageHydrationData{
		Metas:        make(map[int64]lite_models.ConvLiteRequest, n),
		MemberCounts: make(map[int64]int, n),
	}
	if n == 0 || !redis.IsReady() {
		out.MissingMetaIDs = conversationIDs
		return out, nil
	}

	raw, err := redis.FetchCommunityRecoPageHydration(ctx, conversationIDs)
	if err != nil {
		out.MissingMetaIDs = conversationIDs
		return out, err
	}

	out.MetaErr = raw.ConvMetaErr
	out.MemberCountsErr = raw.MemberCountsErr

	for i, id := range conversationIDs {
		if raw.ConvMetaFound[i] {
			var meta lite_models.ConvLiteRequest
			if redis.UnmarshalMsgPackString(raw.ConvMetaRaw[i], &meta) == nil {
				out.Metas[id] = meta
			} else {
				out.MissingMetaIDs = append(out.MissingMetaIDs, id)
			}
		} else {
			out.MissingMetaIDs = append(out.MissingMetaIDs, id)
		}

		resolvedCount := false
		if raw.SpeedCommFound[i] {
			var comm lite_models.CommunityLiteRequest
			if redis.UnmarshalMsgPackString(raw.SpeedCommRaw[i], &comm) == nil && comm.MemberCount >= 0 {
				out.MemberCounts[id] = comm.MemberCount
				resolvedCount = true
			}
		}
		if !resolvedCount && raw.ParticipantCounts[i] > 0 {
			out.MemberCounts[id] = int(raw.ParticipantCounts[i])
		}
	}

	return out, nil
}

// GetFriendsPublicCommunities agrège en un seul Pipeline Redis (SMEMBERS par ami)
// le nombre d'amis directs membres de chaque communauté publique, sans map intermédiaire.
func GetFriendsPublicCommunities(ctx context.Context, friendIDs []int64) (map[int64]int, error) {
	counts := make(map[int64]int)
	if len(friendIDs) == 0 || !isCommunityRecoCacheReady() {
		return counts, nil
	}

	// Dédupliquer friendIDs uniquement si nécessaire (>1 ami)
	uniqueFriends := friendIDs
	if len(friendIDs) > 1 {
		seenIDs := make(map[int64]struct{}, len(friendIDs))
		uniqueFriends = make([]int64, 0, len(friendIDs))
		for _, fid := range friendIDs {
			if _, dup := seenIDs[fid]; dup {
				continue
			}
			seenIDs[fid] = struct{}{}
			uniqueFriends = append(uniqueFriends, fid)
		}
	}

	var seenForFriend map[int64]struct{}
	err := redis.UserPublicComms.ForEachSMembersBatch(ctx, uniqueFriends, func(_ int64, members []string) {
		if seenForFriend == nil {
			seenForFriend = make(map[int64]struct{}, len(members))
		} else {
			clear(seenForFriend)
		}
		for _, rawID := range members {
			convID := pkg.ParseInt64(rawID)
			if convID <= 0 {
				continue
			}
			if _, dup := seenForFriend[convID]; dup {
				continue
			}
			seenForFriend[convID] = struct{}{}
			counts[convID]++
		}
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

// ============================================================================
// 4. CLASSEMENT GLOBAL PRÉCALCULÉ (community:reco:ranked:{lang})
// ============================================================================

// GetRankedCommunitiesByLang lit l'ensemble du ZSET classé par score décroissant.
func GetRankedCommunitiesByLang(ctx context.Context, lang string) ([]RankedCommunityEntry, error) {
	if !isCommunityRecoCacheReady() {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le cache de recommandation de communautés est indisponible.",
			numan_error.New("community reco redis collections not initialized"),
		)
	}
	zs, err := redis.CommunityRecoRanked.ZRevRangeWithScores(ctx, lang, 0, -1)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire le classement des communautés depuis le cache.",
			err,
		)
	}

	out := make([]RankedCommunityEntry, 0, len(zs))
	for _, z := range zs {
		var convID int64
		switch v := z.Member.(type) {
		case string:
			convID = pkg.ParseInt64(v)
		default:
			convID = pkg.ParseInt64(fmt.Sprintf("%v", v))
		}
		if convID <= 0 {
			continue
		}
		out = append(out, RankedCommunityEntry{
			ConversationID: convID,
			Score:          z.Score,
		})
	}
	return out, nil
}

// ReplaceRankedCommunitiesByLang remplace atomiquement (MULTI/EXEC) le ZSET de classement pour une langue.
func ReplaceRankedCommunitiesByLang(ctx context.Context, lang string, entries []RankedCommunityEntry) error {
	if !isCommunityRecoCacheReady() {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le cache de recommandation de communautés est indisponible.",
			numan_error.New("community reco redis collections not initialized"),
		)
	}
	members := make([]redis.ZMember, 0, len(entries))
	for _, e := range entries {
		if e.ConversationID <= 0 {
			continue
		}
		members = append(members, redis.ZMember{
			Score:  e.Score,
			Member: strconv.FormatInt(e.ConversationID, 10),
		})
	}
	invalidateCommunityRecoRankedLocalCache(lang)
	return redis.CommunityRecoRanked.ZSetReplaceAtomic(ctx, lang, members, 0)
}

// UpsertRankedCommunityScore insère ou met à jour le score d'une communauté dans le ZSET de sa langue.
func UpsertRankedCommunityScore(ctx context.Context, lang string, conversationID int64, score float64) error {
	if lang == "" || conversationID <= 0 || !isCommunityRecoCacheReady() {
		return nil
	}
	invalidateCommunityRecoRankedLocalCache(lang)
	return redis.CommunityRecoRanked.ZAdd(ctx, lang, score, strconv.FormatInt(conversationID, 10))
}

// IndexNewCommunityInSpeedCache regroupe en 1 seul Pipeline CoreClient (1 RTT) toute l'indexation L1
// lors de la création d'une communauté publique : ConvMeta, ConvParticipants, ConvMembers,
// SpeedCommunity, CommunitiesLex, UserPublicComms, CommunityRecoRanked et InboxActivity.
func IndexNewCommunityInSpeedCache(
	ctx context.Context,
	fullConversation conversation_models.ConversationPayload,
	members []member_models.MemberPayload,
	communitySearchRecord lite_models.CommunityLiteRequest,
	publicCommUserIDs []int64,
	lang string,
	initialScore float64,
	callerID int64,
) (int64, error) {
	if lang != "" && isCommunityRecoCacheReady() {
		invalidateCommunityRecoRankedLocalCache(lang)
	}
	convLite := service.ToConvLiteRequest(fullConversation)
	writes := make([]redis.MemberSpeedCacheWrite, len(members))
	for i := range members {
		m := members[i]
		writes[i] = redis.MemberSpeedCacheWrite{
			ConversationID: m.ConversationID,
			UserID:         m.UserID,
			Data: lite_models.MemberLiteRequest{
				ConversationID:    m.ConversationID,
				UserID:            m.UserID,
				Role:              m.Role,
				Settings:          service.ToMemberSettingsLite(m.Settings),
				FrozenMessageID:   m.FrozenMessageID,
				LastReadMessageID: m.LastReadMessageID,
				UnreadCount:       m.UnreadCount,
				JoinedAt:          m.JoinedAt,
			},
		}
	}
	lexValue := strings.ToLower(communitySearchRecord.Name) + ":" + strconv.FormatInt(communitySearchRecord.ID, 10)
	nowMs := domain.NowMillis()
	if err := redis.ExecCreateCommunitySpeedCachePipeline(
		ctx,
		fullConversation.ID,
		convLite,
		writes,
		communitySearchRecord,
		variables.LexicographicGlobalKey,
		lexValue,
		publicCommUserIDs,
		lang,
		initialScore,
		callerID,
		nowMs,
	); err != nil {
		return -1, err
	}
	return nowMs, nil
}

// GetRankedCommunityScore retourne le score actuel d'une communauté dans le ZSET de sa langue.
func GetRankedCommunityScore(ctx context.Context, lang string, conversationID int64) (float64, bool, error) {
	if lang == "" || conversationID <= 0 || !isCommunityRecoCacheReady() {
		return 0, false, nil
	}
	score, err := redis.CommunityRecoRanked.ZScore(ctx, lang, strconv.FormatInt(conversationID, 10))
	if err != nil {
		if numan_error.Is(err, redis.ErrNotFound) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return score, true, nil
}

// RemoveRankedCommunity supprime une communauté du ZSET de classement d'une langue.
func RemoveRankedCommunity(ctx context.Context, lang string, conversationID int64) error {
	if lang == "" || conversationID <= 0 || !isCommunityRecoCacheReady() {
		return nil
	}
	invalidateCommunityRecoRankedLocalCache(lang)
	return redis.CommunityRecoRanked.ZRem(ctx, lang, strconv.FormatInt(conversationID, 10))
}

// ============================================================================
// 5. ÉPINGLAGES ADMINISTRATIFS (community:reco:pins:{lang})
// ============================================================================

// GetCommunityPinsByLang retourne la map slot (1-based) -> conversation_id pour une langue.
func GetCommunityPinsByLang(ctx context.Context, lang string) (map[int]int64, error) {
	pins := make(map[int]int64)
	if lang == "" || !isCommunityRecoCacheReady() {
		return pins, nil
	}
	raw, err := redis.CommunityRecoPins.HGetAll(ctx, lang)
	if err != nil {
		if numan_error.Is(err, redis.ErrNotFound) {
			return pins, nil
		}
		return nil, err
	}
	for slotStr, convStr := range raw {
		slot, errSlot := strconv.Atoi(slotStr)
		convID := pkg.ParseInt64(convStr)
		if errSlot != nil || slot <= 0 || convID <= 0 {
			continue
		}
		pins[slot] = convID
	}
	return pins, nil
}

// SetCommunityPinInCache enregistre un slot épinglé dans community:reco:pins:{lang}.
func SetCommunityPinInCache(ctx context.Context, lang string, slot int, conversationID int64) error {
	if lang == "" || slot <= 0 || conversationID <= 0 || !isCommunityRecoCacheReady() {
		return nil
	}
	invalidateCommunityRecoPinsLocalCache(lang)
	return redis.CommunityRecoPins.HSet(ctx, lang, strconv.Itoa(slot), strconv.FormatInt(conversationID, 10))
}

// DeleteCommunityPinInCache supprime un slot épinglé dans community:reco:pins:{lang}.
func DeleteCommunityPinInCache(ctx context.Context, lang string, slot int) error {
	if lang == "" || slot <= 0 || !isCommunityRecoCacheReady() {
		return nil
	}
	invalidateCommunityRecoPinsLocalCache(lang)
	return redis.CommunityRecoPins.HDel(ctx, lang, strconv.Itoa(slot))
}

// ReplaceCommunityPinsByLang remplace atomiquement (MULTI/EXEC) le HASH des pins d'une langue.
func ReplaceCommunityPinsByLang(ctx context.Context, lang string, pins map[int]int64) error {
	if lang == "" || !isCommunityRecoCacheReady() {
		return nil
	}
	fields := make(map[string]any, len(pins))
	for slot, convID := range pins {
		if slot <= 0 || convID <= 0 {
			continue
		}
		fields[strconv.Itoa(slot)] = strconv.FormatInt(convID, 10)
	}
	invalidateCommunityRecoPinsLocalCache(lang)
	return redis.CommunityRecoPins.HashReplaceAtomic(ctx, lang, fields, 0)
}

// RemoveCommunityPinByConversationID supprime toute entrée pointant vers conversationID dans le HASH pins d'une langue.
func RemoveCommunityPinByConversationID(ctx context.Context, lang string, conversationID int64) error {
	if lang == "" || conversationID <= 0 || !isCommunityRecoCacheReady() {
		return nil
	}
	invalidateCommunityRecoPinsLocalCache(lang)
	pins, err := GetCommunityPinsByLang(ctx, lang)
	if err != nil {
		return err
	}
	var slotsToDelete []string
	for slot, cid := range pins {
		if cid == conversationID {
			slotsToDelete = append(slotsToDelete, strconv.Itoa(slot))
		}
	}
	if len(slotsToDelete) == 0 {
		return nil
	}
	return redis.CommunityRecoPins.HDel(ctx, lang, slotsToDelete...)
}

// ============================================================================
// 6. LECTURES BATCH TÉLÉMÉTRIE & HYDRATATION (WORKER & READ PATH)
// ============================================================================

// GetCommunity7DayMessageCounts somme en un seul Pipeline Redis (HMGET sur chaque date)
// le nombre de messages reçus par chaque communauté sur la fenêtre de dates fournie.
func GetCommunity7DayMessageCounts(ctx context.Context, conversationIDs []int64, dates []string) (map[int64]int64, error) {
	return sumDailyHashCounts(ctx, redis.CommunityRecoMsgCount, conversationIDs, dates)
}

// GetCommunity7DayGrowthCounts somme en un seul Pipeline Redis (HMGET sur chaque date)
// le nombre de nouvelles adhésions pour chaque communauté sur la fenêtre de dates fournie.
func GetCommunity7DayGrowthCounts(ctx context.Context, conversationIDs []int64, dates []string) (map[int64]int64, error) {
	return sumDailyHashCounts(ctx, redis.CommunityRecoGrowth, conversationIDs, dates)
}

func sumDailyHashCounts(ctx context.Context, col *redis.Collection, conversationIDs []int64, dates []string) (map[int64]int64, error) {
	totals := make(map[int64]int64, len(conversationIDs))
	if len(conversationIDs) == 0 || len(dates) == 0 || !redis.IsReady() || col == nil {
		return totals, nil
	}

	fields := make([]string, len(conversationIDs))
	for i, cid := range conversationIDs {
		fields[i] = strconv.FormatInt(cid, 10)
	}

	dateIDs := make([]any, len(dates))
	for i, d := range dates {
		dateIDs[i] = d
	}

	rows, err := col.HMGetBatch(ctx, dateIDs, fields)
	if err != nil {
		return nil, err
	}

	for _, vals := range rows {
		for idx, raw := range vals {
			if raw == nil || idx >= len(conversationIDs) {
				continue
			}
			var parsed int64
			switch v := raw.(type) {
			case string:
				parsed = pkg.ParseInt64(v)
			case []byte:
				parsed = pkg.ParseInt64(string(v))
			case int64:
				parsed = v
			}
			if parsed > 0 {
				totals[conversationIDs[idx]] += parsed
			}
		}
	}
	return totals, nil
}

// GetCommunity7DayUniqueAuthors calcule la cardinalité union sur les 7 buckets HyperLogLog
// pour chaque communauté via PFCountBatch (Cluster-safe).
func GetCommunity7DayUniqueAuthors(ctx context.Context, conversationIDs []int64, dates []string) (map[int64]int64, error) {
	result := make(map[int64]int64, len(conversationIDs))
	if len(conversationIDs) == 0 || len(dates) == 0 || !isCommunityRecoCacheReady() {
		return result, nil
	}

	groups := make([][]any, len(conversationIDs))
	for i, cid := range conversationIDs {
		group := make([]any, len(dates))
		for j, dateBucket := range dates {
			group[j] = CommunityRecoAuthorsKey(cid, dateBucket)
		}
		groups[i] = group
	}

	counts, err := redis.CommunityRecoAuthors.PFCountBatch(ctx, groups)
	if err != nil {
		return nil, err
	}
	for i, count := range counts {
		if count > 0 {
			result[conversationIDs[i]] = count
		}
	}
	return result, nil
}

// GetConvMetaBatch récupère un lot de ConvMeta (ConvLiteRequest) depuis Redis via MGET.
func GetConvMetaBatch(ctx context.Context, conversationIDs []int64) (map[int64]lite_models.ConvLiteRequest, []int64, error) {
	found := make(map[int64]lite_models.ConvLiteRequest, len(conversationIDs))
	if len(conversationIDs) == 0 {
		return found, nil, nil
	}
	if !redis.IsReady() || redis.ConvMeta == nil {
		return found, conversationIDs, nil
	}

	res, err := redis.ConvMeta.GetMany(ctx, conversationIDs)
	if err != nil {
		return nil, conversationIDs, err
	}

	missing := append([]int64(nil), res.MissingIDs...)
	for id, raw := range res.Found {
		var meta lite_models.ConvLiteRequest
		if errUnmarshal := msgpack.Unmarshal(raw, &meta); errUnmarshal != nil {
			missing = append(missing, id)
			continue
		}
		found[id] = meta
	}
	return found, missing, nil
}

// GetCommunityMemberCountsBatch récupère le nombre de membres des communautés en batch
// depuis SpeedCommunity (avec repli pipelined SCARD sur ConvParticipants si absent).
func GetCommunityMemberCountsBatch(ctx context.Context, conversationIDs []int64) (map[int64]int, error) {
	counts := make(map[int64]int, len(conversationIDs))
	if len(conversationIDs) == 0 || !redis.IsReady() {
		return counts, nil
	}

	var missing []int64
	if redis.SpeedCommunity != nil {
		res, err := redis.SpeedCommunity.GetMany(ctx, conversationIDs)
		if err == nil {
			for id, raw := range res.Found {
				var comm lite_models.CommunityLiteRequest
				if msgpack.Unmarshal(raw, &comm) == nil && comm.MemberCount >= 0 {
					counts[id] = comm.MemberCount
				} else {
					missing = append(missing, id)
				}
			}
			missing = append(missing, res.MissingIDs...)
		} else {
			missing = conversationIDs
		}
	} else {
		missing = conversationIDs
	}

	if len(missing) > 0 && redis.ConvParticipants != nil {
		if cards, err := redis.ConvParticipants.SCardBatch(ctx, missing); err == nil {
			for cid, card := range cards {
				if card > 0 {
					counts[cid] = int(card)
				}
			}
		}
	}
	return counts, nil
}

// GetUsersLiteBatch récupère un lot d'objets UserLiteRequest (dont TrustScore) depuis Redis L1 en O(1) RTT.
func GetUsersLiteBatch(ctx context.Context, userIDs []int64) (map[int64]lite_models.UserLiteRequest, error) {
	if len(userIDs) == 0 || !redis.IsReady() || redis.UsersLite == nil {
		return make(map[int64]lite_models.UserLiteRequest), nil
	}

	var found map[int64]lite_models.UserLiteRequest
	const chunkSize = 500
	for start := 0; start < len(userIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(userIDs) {
			end = len(userIDs)
		}
		chunk := userIDs[start:end]
		raws, okFlags, err := redis.UsersLite.MGetInt64Strings(ctx, chunk)
		if err != nil {
			return nil, err
		}
		for i, ok := range okFlags {
			if !ok || len(raws[i]) == 0 {
				continue
			}
			uid := chunk[i]
			if found != nil {
				if _, dup := found[uid]; dup {
					continue
				}
			}
			var u lite_models.UserLiteRequest
			if redis.UnmarshalMsgPackString(raws[i], &u) == nil {
				if found == nil {
					found = make(map[int64]lite_models.UserLiteRequest, len(userIDs))
				}
				found[uid] = u
			}
		}
	}
	if found == nil {
		return make(map[int64]lite_models.UserLiteRequest), nil
	}
	return found, nil
}
