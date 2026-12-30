package redis

import (
	"bytes"
	"context"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	goredis "github.com/redis/go-redis/v9"
)

// AuditCoreL1Prefetch regroupe en 1 seul pipeline Redis Core les lectures L1 nécessaires
// à ResolveAdminAuditService (profil cible UsersLite/UsersAuth + ModeratorStats des modérateurs/cible).
type AuditCoreL1Prefetch struct {
	TargetLiteRaw   string
	TargetLiteFound bool
	TargetAuthRaw   string
	TargetAuthFound bool
	ModStatsRaw     []string
	ModStatsFound   []bool
	ModStatsErr     error
}

// PrefetchAuditCoreL1 charge en un seul RTT Redis Core UsersLite(target), UsersAuth(target) et
// les entrées ModeratorStats demandées.
func PrefetchAuditCoreL1(ctx context.Context, targetUserID int64, includeTargetUser bool, modStatsIDs []int64) AuditCoreL1Prefetch {
	res := AuditCoreL1Prefetch{}
	if len(modStatsIDs) > 0 {
		res.ModStatsRaw = make([]string, len(modStatsIDs))
		res.ModStatsFound = make([]bool, len(modStatsIDs))
		if ModeratorStats == nil {
			res.ModStatsErr = numan_error.New("ModeratorStats nil")
			return res
		}
	}

	coreClient := redisgo.CoreClient()
	wantTarget := includeTargetUser && targetUserID > 0
	liteOnCore := wantTarget && UsersLite.IsReady() && UsersLite.client == coreClient
	authOnCore := wantTarget && UsersAuth.IsReady() && UsersAuth.client == coreClient
	modsOnCore := len(modStatsIDs) > 0 && ModeratorStats.IsReady() && ModeratorStats.client == coreClient

	if coreClient != nil && (liteOnCore || authOnCore || modsOnCore) {
		pipe := coreClient.Pipeline()
		var liteCmd, authCmd *goredis.StringCmd
		if liteOnCore {
			liteCmd = pipe.Get(ctx, UsersLite.KeyInt64(targetUserID))
		}
		if authOnCore {
			authCmd = pipe.Get(ctx, UsersAuth.KeyInt64(targetUserID))
		}
		var modCmds []*goredis.StringCmd
		if modsOnCore {
			modCmds = make([]*goredis.StringCmd, len(modStatsIDs))
			for i, id := range modStatsIDs {
				if id > 0 {
					modCmds[i] = pipe.Get(ctx, ModeratorStats.KeyInt64(id))
				}
			}
		}

		_, _ = pipe.Exec(ctx)

		if liteCmd != nil {
			if raw, err := liteCmd.Result(); err == nil {
				res.TargetLiteRaw = raw
				res.TargetLiteFound = true
			}
		}
		if authCmd != nil {
			if raw, err := authCmd.Result(); err == nil {
				res.TargetAuthRaw = raw
				res.TargetAuthFound = true
			}
		}
		for i, cmd := range modCmds {
			if cmd == nil {
				continue
			}
			raw, err := cmd.Result()
			if err == nil {
				res.ModStatsRaw[i] = raw
				res.ModStatsFound[i] = true
			} else if !numan_error.Is(err, goredis.Nil) && res.ModStatsErr == nil {
				res.ModStatsErr = err
			}
		}
	}

	// Fallbacks si une collection n'est pas rattachée à CoreClient
	if wantTarget && !liteOnCore && UsersLite.IsReady() {
		if raws, found, err := UsersLite.MGetInt64Strings(ctx, []int64{targetUserID}); err == nil && len(found) == 1 && found[0] {
			res.TargetLiteRaw = raws[0]
			res.TargetLiteFound = true
		}
	}
	if wantTarget && !authOnCore && UsersAuth.IsReady() {
		if raws, found, err := UsersAuth.MGetInt64Strings(ctx, []int64{targetUserID}); err == nil && len(found) == 1 && found[0] {
			res.TargetAuthRaw = raws[0]
			res.TargetAuthFound = true
		}
	}
	if len(modStatsIDs) > 0 && !modsOnCore {
		if !ModeratorStats.IsReady() {
			res.ModStatsErr = ErrNotInitialized
			return res
		}
		raws, found, err := ModeratorStats.MGetInt64Strings(ctx, modStatsIDs)
		if err != nil {
			res.ModStatsErr = err
			return res
		}
		res.ModStatsRaw = raws
		res.ModStatsFound = found
	}

	return res
}

// UsersLiteAndAuthL1Result contient les payloads bruts MsgPack UsersLite et UsersAuth récupérés en 1 RTT L1.
type UsersLiteAndAuthL1Result struct {
	LiteRaw   []string
	LiteFound []bool
	AuthRaw   []string
	AuthFound []bool
}

// PrefetchUsersLiteAndAuthL1 récupère en un seul pipeline Redis Core UsersLite et UsersAuth pour un lot d'utilisateurs.
func PrefetchUsersLiteAndAuthL1(ctx context.Context, userIDs []int64) UsersLiteAndAuthL1Result {
	n := len(userIDs)
	res := UsersLiteAndAuthL1Result{
		LiteRaw:   make([]string, n),
		LiteFound: make([]bool, n),
		AuthRaw:   make([]string, n),
		AuthFound: make([]bool, n),
	}
	if n == 0 {
		return res
	}

	coreClient := redisgo.CoreClient()
	liteOnCore := UsersLite.IsReady() && UsersLite.client == coreClient
	authOnCore := UsersAuth.IsReady() && UsersAuth.client == coreClient

	if coreClient != nil && (liteOnCore || authOnCore) {
		pipe := coreClient.Pipeline()
		var liteCmds, authCmds []*goredis.StringCmd
		if liteOnCore {
			liteCmds = make([]*goredis.StringCmd, n)
			for i, uid := range userIDs {
				if uid > 0 {
					liteCmds[i] = pipe.Get(ctx, UsersLite.KeyInt64(uid))
				}
			}
		}
		if authOnCore {
			authCmds = make([]*goredis.StringCmd, n)
			for i, uid := range userIDs {
				if uid > 0 {
					authCmds[i] = pipe.Get(ctx, UsersAuth.KeyInt64(uid))
				}
			}
		}

		_, _ = pipe.Exec(ctx)

		for i, cmd := range liteCmds {
			if cmd != nil {
				if raw, err := cmd.Result(); err == nil {
					res.LiteRaw[i] = raw
					res.LiteFound[i] = true
				}
			}
		}
		for i, cmd := range authCmds {
			if cmd != nil {
				if raw, err := cmd.Result(); err == nil {
					res.AuthRaw[i] = raw
					res.AuthFound[i] = true
				}
			}
		}
	}

	if !liteOnCore && UsersLite.IsReady() {
		if raws, found, err := UsersLite.MGetInt64Strings(ctx, userIDs); err == nil {
			res.LiteRaw = raws
			res.LiteFound = found
		}
	}
	if !authOnCore && UsersAuth.IsReady() {
		if raws, found, err := UsersAuth.MGetInt64Strings(ctx, userIDs); err == nil {
			res.AuthRaw = raws
			res.AuthFound = found
		}
	}

	return res
}

// AuditObjectWrite représente une écriture objet MsgPack indexée par int64.
type AuditObjectWrite struct {
	ID   int64
	Data any
}

// AuditSessionBlacklistWrite représente un tombstone de session révoquée.
type AuditSessionBlacklistWrite struct {
	Key string
	TTL time.Duration
}

// AuditBanSetAdd représente un ajout O(1) dans un Set BanEvasionIdentityBlacklist.
type AuditBanSetAdd struct {
	SetKey string
	Member string
}

// AuditRecentSubnetWrite représente un marquage temporaire de sous-réseau banni (SET EX).
type AuditRecentSubnetWrite struct {
	Key string
	TTL time.Duration
}

// AuditCoreCommitOps regroupe toutes les mutations Redis Core d'une résolution d'audit en un seul pipeline.
type AuditCoreCommitOps struct {
	RemoveQueueName     string
	RemoveQueueReportID int64

	UserLiteWrites []AuditObjectWrite
	UserLexMember  string
	UserLangKey    int
	UserLangUID    int64

	UserAuthWrites      []AuditObjectWrite
	InvalidateUserAuths []int64

	SessionBlacklists []AuditSessionBlacklistWrite
	EnqueueItems      []EnqueueItem

	SteganoBanUserID int64
	BanSetAdds       []AuditBanSetAdd
	RecentSubnets    []AuditRecentSubnetWrite

	TrustScoreQueueKey string
	TrustScorePayload  []byte

	ModStatsWrites []AuditObjectWrite

	TicketReportID int64
	TicketData     any
}

// AuditCoreCommitResult expose les erreurs par catégorie afin de préserver exactement les logs et contrats d'erreur.
type AuditCoreCommitResult struct {
	QueueRemoveErr      error
	UserLiteErr         error
	UserLexErr          error
	UserLangErr         error
	UserAuthWriteErr    error
	UserAuthInvalErr    error
	SessionBlacklistErr error
	EnqueueErr          error
	SteganoBanErr       error
	BanSetErr           error
	RecentSubnetErr     error
	TrustScoreErr       error
	ModStatsErr         error
	TicketErr           error
}

// CommitAuditCorePipeline exécute en 1 seul pipeline Redis Core l'ensemble des écritures L1 d'un audit admin.
func CommitAuditCorePipeline(ctx context.Context, ops AuditCoreCommitOps) AuditCoreCommitResult {
	var res AuditCoreCommitResult
	coreClient := redisgo.CoreClient()

	if coreClient == nil {
		return commitAuditCoreSequential(ctx, ops)
	}

	var msgpackBufArr [16]*bytes.Buffer
	msgpackBufs := msgpackBufArr[:0]
	var asyncBufArr [8]*asyncEventEncoder
	asyncBufs := asyncBufArr[:0]
	defer func() {
		for _, b := range msgpackBufs {
			releaseMsgPackBuf(b)
		}
		for _, b := range asyncBufs {
			if b != nil {
				asyncEventBufPool.Put(b)
			}
		}
	}()

	pipe := coreClient.Pipeline()
	hasCmds := false

	// 1. Retrait de la file d'attente modération
	var queueRemCmd *goredis.IntCmd
	if ops.RemoveQueueName != "" && ops.RemoveQueueReportID > 0 && ModerationQueues != nil {
		if ModerationQueues.IsReady() && ModerationQueues.client == coreClient {
			queueRemCmd = pipe.ZRem(ctx, ModerationQueues.Key(ops.RemoveQueueName), strconv.FormatInt(ops.RemoveQueueReportID, 10))
			hasCmds = true
		} else if ModerationQueues.IsReady() {
			res.QueueRemoveErr = ModerationQueues.ZRem(ctx, ops.RemoveQueueName, strconv.FormatInt(ops.RemoveQueueReportID, 10))
		}
	}

	// 2. UsersLite writes
	var userLiteCmds []*goredis.StatusCmd
	if len(ops.UserLiteWrites) > 0 && UsersLite != nil {
		if UsersLite.IsReady() && UsersLite.client == coreClient {
			userLiteCmds = make([]*goredis.StatusCmd, 0, len(ops.UserLiteWrites))
			for _, w := range ops.UserLiteWrites {
				buf, err := marshalMsgPackToBuf(w.Data)
				if err != nil {
					if res.UserLiteErr == nil {
						res.UserLiteErr = err
					}
					continue
				}
				msgpackBufs = append(msgpackBufs, buf)
				userLiteCmds = append(userLiteCmds, pipe.Set(ctx, UsersLite.KeyInt64(w.ID), buf.Bytes(), UsersLite.DefaultTTL))
				hasCmds = true
			}
		} else if UsersLite.IsReady() {
			for _, w := range ops.UserLiteWrites {
				if err := UsersLite.SetObjectInt64(ctx, w.ID, w.Data); err != nil && res.UserLiteErr == nil {
					res.UserLiteErr = err
				}
			}
		}
	}

	// 3. UsersLex & UsersLang (réhydratation SPEED cache lorsque UsersLite était absent)
	var userLexCmd *goredis.IntCmd
	if ops.UserLexMember != "" && UsersLex != nil {
		if UsersLex.IsReady() && UsersLex.client == coreClient {
			userLexCmd = pipe.ZAdd(ctx, UsersLex.Key(variables.LexicographicGlobalKey), goredis.Z{
				Score:  0,
				Member: ops.UserLexMember,
			})
			hasCmds = true
		} else if UsersLex.IsReady() {
			res.UserLexErr = UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, ops.UserLexMember)
		}
	}
	var userLangCmd *goredis.IntCmd
	if ops.UserLangUID > 0 && ops.UserLangKey >= 0 && UsersLang != nil {
		if UsersLang.IsReady() && UsersLang.client == coreClient {
			userLangCmd = pipe.SAdd(ctx, UsersLang.Key(ops.UserLangKey), ops.UserLangUID)
			hasCmds = true
		} else if UsersLang.IsReady() {
			res.UserLangErr = UsersLang.SAdd(ctx, ops.UserLangKey, ops.UserLangUID)
		}
	}

	// 4. UsersAuth hydration & invalidations
	var userAuthWriteCmds []*goredis.StatusCmd
	if len(ops.UserAuthWrites) > 0 && UsersAuth != nil {
		if UsersAuth.IsReady() && UsersAuth.client == coreClient {
			userAuthWriteCmds = make([]*goredis.StatusCmd, 0, len(ops.UserAuthWrites))
			for _, w := range ops.UserAuthWrites {
				buf, err := marshalMsgPackToBuf(w.Data)
				if err != nil {
					if res.UserAuthWriteErr == nil {
						res.UserAuthWriteErr = err
					}
					continue
				}
				msgpackBufs = append(msgpackBufs, buf)
				userAuthWriteCmds = append(userAuthWriteCmds, pipe.Set(ctx, UsersAuth.KeyInt64(w.ID), buf.Bytes(), UsersAuth.DefaultTTL))
				hasCmds = true
			}
		} else if UsersAuth.IsReady() {
			for _, w := range ops.UserAuthWrites {
				if err := UsersAuth.SetObjectInt64(ctx, w.ID, w.Data); err != nil && res.UserAuthWriteErr == nil {
					res.UserAuthWriteErr = err
				}
			}
		}
	}
	var userAuthInvalCmds []*goredis.IntCmd
	if len(ops.InvalidateUserAuths) > 0 && UsersAuth != nil {
		if UsersAuth.IsReady() && UsersAuth.client == coreClient {
			userAuthInvalCmds = make([]*goredis.IntCmd, 0, len(ops.InvalidateUserAuths))
			for _, uid := range ops.InvalidateUserAuths {
				if uid > 0 {
					userAuthInvalCmds = append(userAuthInvalCmds, pipe.Del(ctx, UsersAuth.KeyInt64(uid)))
					hasCmds = true
				}
			}
		} else if UsersAuth.IsReady() {
			for _, uid := range ops.InvalidateUserAuths {
				if uid > 0 {
					if err := UsersAuth.DeleteObject(ctx, uid); err != nil && res.UserAuthInvalErr == nil {
						res.UserAuthInvalErr = err
					}
				}
			}
		}
	}

	// 5. Session blacklist tombstones
	var sessionBlacklistCmds []*goredis.StatusCmd
	if len(ops.SessionBlacklists) > 0 && SessionBlacklist != nil {
		if SessionBlacklist.IsReady() && SessionBlacklist.client == coreClient {
			sessionBlacklistCmds = make([]*goredis.StatusCmd, 0, len(ops.SessionBlacklists))
			for _, sb := range ops.SessionBlacklists {
				sessionBlacklistCmds = append(sessionBlacklistCmds, pipe.Set(ctx, SessionBlacklist.Key(sb.Key), "revoked", sb.TTL))
				hasCmds = true
			}
		} else if SessionBlacklist.IsReady() {
			for _, sb := range ops.SessionBlacklists {
				if err := SessionBlacklist.SetRawWithTTL(ctx, sb.Key, "revoked", sb.TTL); err != nil && res.SessionBlacklistErr == nil {
					res.SessionBlacklistErr = err
				}
			}
		}
	}

	// 6. Write-Behind EnqueueDB items (sharded RPUSH + HINCRBY + HSETNX)
	type enqueueCmdGroup struct {
		rpush  *goredis.IntCmd
		hincr  *goredis.IntCmd
		hsetnx *goredis.BoolCmd
	}
	var enqueueCmds []enqueueCmdGroup
	if len(ops.EnqueueItems) > 0 {
		now := domain.NowMillis()
		enqueueCmds = make([]enqueueCmdGroup, 0, len(ops.EnqueueItems))
		for _, item := range ops.EnqueueItems {
			event := AsyncEvent{
				ID:        item.ID,
				Type:      item.Entity,
				Action:    item.Action,
				Payload:   item.Data,
				Targets:   item.Target,
				Timestamp: now,
			}
			buf, encoded, err := marshalAsyncEvent(event)
			if err != nil {
				if res.EnqueueErr == nil {
					res.EnqueueErr = numan_error.NewInternal(err)
				}
				continue
			}
			asyncBufs = append(asyncBufs, buf)
			keyForSharding := item.ID
			if item.PartitionKey != 0 {
				keyForSharding = item.PartitionKey
			}
			shardID := int(getShardID(keyForSharding))
			queueKey := QueueShardKey(shardID)
			statsKey := StatsShardKey(shardID)
			enqueueCmds = append(enqueueCmds, enqueueCmdGroup{
				rpush:  pipe.RPush(ctx, queueKey, encoded),
				hincr:  pipe.HIncrBy(ctx, statsKey, "count", 1),
				hsetnx: pipe.HSetNX(ctx, statsKey, "ts", now),
			})
			hasCmds = true
		}
	}

	// 7. Anti-evasion L1 (SteganoBanlist + BanEvasionIdentityBlacklist sets + recent subnets)
	var steganoCmd *goredis.IntCmd
	if ops.SteganoBanUserID > 0 && SteganoBanlist != nil && SteganoBanlist.IsReady() {
		if SteganoBanlist.client == coreClient {
			steganoCmd = pipe.SAdd(ctx, SteganoBanlist.Key("global"), strconv.FormatInt(ops.SteganoBanUserID, 10))
			hasCmds = true
		} else {
			res.SteganoBanErr = SteganoBanlist.SAdd(ctx, "global", strconv.FormatInt(ops.SteganoBanUserID, 10))
		}
	}

	var banSetCmds []*goredis.IntCmd
	if len(ops.BanSetAdds) > 0 && BanEvasionIdentityBlacklist != nil && BanEvasionIdentityBlacklist.IsReady() {
		if BanEvasionIdentityBlacklist.client == coreClient {
			banSetCmds = make([]*goredis.IntCmd, 0, len(ops.BanSetAdds))
			for _, add := range ops.BanSetAdds {
				banSetCmds = append(banSetCmds, pipe.SAdd(ctx, BanEvasionIdentityBlacklist.Key(add.SetKey), add.Member))
				hasCmds = true
			}
		} else {
			for _, add := range ops.BanSetAdds {
				if err := BanEvasionIdentityBlacklist.SAdd(ctx, add.SetKey, add.Member); err != nil && res.BanSetErr == nil {
					res.BanSetErr = err
				}
			}
		}
	}

	var subnetCmds []*goredis.StatusCmd
	if len(ops.RecentSubnets) > 0 && BanEvasionIdentityBlacklist != nil && BanEvasionIdentityBlacklist.IsReady() {
		if BanEvasionIdentityBlacklist.client == coreClient {
			subnetCmds = make([]*goredis.StatusCmd, 0, len(ops.RecentSubnets))
			for _, sub := range ops.RecentSubnets {
				subnetCmds = append(subnetCmds, pipe.Set(ctx, BanEvasionIdentityBlacklist.Key(sub.Key), "1", sub.TTL))
				hasCmds = true
			}
		} else {
			for _, sub := range ops.RecentSubnets {
				if err := BanEvasionIdentityBlacklist.SetRawWithTTL(ctx, sub.Key, "1", sub.TTL); err != nil && res.RecentSubnetErr == nil {
					res.RecentSubnetErr = err
				}
			}
		}
	}

	// 8. TrustScore worker event (LPUSH)
	var trustCmd *goredis.IntCmd
	if len(ops.TrustScorePayload) > 0 && ops.TrustScoreQueueKey != "" {
		if WorkerQueue.IsReady() && WorkerQueue.client == coreClient {
			trustCmd = pipe.LPush(ctx, WorkerQueue.Key(ops.TrustScoreQueueKey), ops.TrustScorePayload)
			hasCmds = true
		} else if WorkerQueue != nil {
			res.TrustScoreErr = WorkerQueue.LPush(ctx, ops.TrustScoreQueueKey, ops.TrustScorePayload)
		} else {
			res.TrustScoreErr = ErrNotInitialized
		}
	}

	// 9. ModeratorStats writes (erreurs bloquantes vérifiées par l'appelant)
	var modStatsCmds []*goredis.StatusCmd
	if len(ops.ModStatsWrites) > 0 {
		if ModeratorStats == nil {
			res.ModStatsErr = numan_error.New("ModeratorStats nil")
		} else if ModeratorStats.IsReady() && ModeratorStats.client == coreClient {
			modStatsCmds = make([]*goredis.StatusCmd, 0, len(ops.ModStatsWrites))
			for _, w := range ops.ModStatsWrites {
				buf, err := marshalMsgPackToBuf(w.Data)
				if err != nil {
					if res.ModStatsErr == nil {
						res.ModStatsErr = err
					}
					continue
				}
				msgpackBufs = append(msgpackBufs, buf)
				modStatsCmds = append(modStatsCmds, pipe.Set(ctx, ModeratorStats.KeyInt64(w.ID), buf.Bytes(), ModeratorStats.DefaultTTL))
				hasCmds = true
			}
		} else {
			for _, w := range ops.ModStatsWrites {
				if err := ModeratorStats.SetObjectInt64(ctx, w.ID, w.Data); err != nil && res.ModStatsErr == nil {
					res.ModStatsErr = err
				}
			}
		}
	}

	// 10. ModerationTicket write (erreur bloquante vérifiée par l'appelant)
	var ticketCmd *goredis.StatusCmd
	if ops.TicketData != nil && ops.TicketReportID > 0 {
		if ModerationTickets == nil {
			res.TicketErr = numan_error.New("ModerationTickets nil")
		} else if ModerationTickets.IsReady() && ModerationTickets.client == coreClient {
			buf, err := marshalMsgPackToBuf(ops.TicketData)
			if err != nil {
				res.TicketErr = err
			} else {
				msgpackBufs = append(msgpackBufs, buf)
				ticketCmd = pipe.Set(ctx, ModerationTickets.KeyInt64(ops.TicketReportID), buf.Bytes(), ModerationTickets.DefaultTTL)
				hasCmds = true
			}
		} else {
			res.TicketErr = ModerationTickets.SetObjectInt64(ctx, ops.TicketReportID, ops.TicketData)
		}
	}

	if !hasCmds {
		return res
	}

	_, _ = pipe.Exec(ctx)

	if queueRemCmd != nil {
		res.QueueRemoveErr = queueRemCmd.Err()
	}
	for _, cmd := range userLiteCmds {
		if err := cmd.Err(); err != nil && res.UserLiteErr == nil {
			res.UserLiteErr = err
		}
	}
	if userLexCmd != nil {
		res.UserLexErr = userLexCmd.Err()
	}
	if userLangCmd != nil {
		res.UserLangErr = userLangCmd.Err()
	}
	for _, cmd := range userAuthWriteCmds {
		if err := cmd.Err(); err != nil && res.UserAuthWriteErr == nil {
			res.UserAuthWriteErr = err
		}
	}
	for _, cmd := range userAuthInvalCmds {
		if err := cmd.Err(); err != nil && !numan_error.Is(err, goredis.Nil) && res.UserAuthInvalErr == nil {
			res.UserAuthInvalErr = err
		}
	}
	for _, cmd := range sessionBlacklistCmds {
		if err := cmd.Err(); err != nil && res.SessionBlacklistErr == nil {
			res.SessionBlacklistErr = err
		}
	}
	for _, grp := range enqueueCmds {
		switch {
		case grp.rpush.Err() != nil && res.EnqueueErr == nil:
			res.EnqueueErr = numan_error.NewInternal(grp.rpush.Err())
		case grp.hincr.Err() != nil && res.EnqueueErr == nil:
			res.EnqueueErr = numan_error.NewInternal(grp.hincr.Err())
		case grp.hsetnx.Err() != nil && res.EnqueueErr == nil:
			res.EnqueueErr = numan_error.NewInternal(grp.hsetnx.Err())
		}
	}
	if steganoCmd != nil {
		res.SteganoBanErr = steganoCmd.Err()
	}
	for _, cmd := range banSetCmds {
		if err := cmd.Err(); err != nil && res.BanSetErr == nil {
			res.BanSetErr = err
		}
	}
	for _, cmd := range subnetCmds {
		if err := cmd.Err(); err != nil && res.RecentSubnetErr == nil {
			res.RecentSubnetErr = err
		}
	}
	if trustCmd != nil {
		res.TrustScoreErr = trustCmd.Err()
	}
	for _, cmd := range modStatsCmds {
		if err := cmd.Err(); err != nil && res.ModStatsErr == nil {
			res.ModStatsErr = err
		}
	}
	if ticketCmd != nil {
		res.TicketErr = ticketCmd.Err()
	}

	return res
}

func commitAuditCoreSequential(ctx context.Context, ops AuditCoreCommitOps) AuditCoreCommitResult {
	var res AuditCoreCommitResult
	if ops.RemoveQueueName != "" && ops.RemoveQueueReportID > 0 && ModerationQueues != nil {
		res.QueueRemoveErr = ModerationQueues.ZRem(ctx, ops.RemoveQueueName, strconv.FormatInt(ops.RemoveQueueReportID, 10))
	}
	if UsersLite != nil {
		for _, w := range ops.UserLiteWrites {
			if err := UsersLite.SetObjectInt64(ctx, w.ID, w.Data); err != nil && res.UserLiteErr == nil {
				res.UserLiteErr = err
			}
		}
	}
	if ops.UserLexMember != "" && UsersLex != nil {
		res.UserLexErr = UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, ops.UserLexMember)
	}
	if ops.UserLangUID > 0 && ops.UserLangKey >= 0 && UsersLang != nil {
		res.UserLangErr = UsersLang.SAdd(ctx, ops.UserLangKey, ops.UserLangUID)
	}
	if UsersAuth != nil {
		for _, w := range ops.UserAuthWrites {
			if err := UsersAuth.SetObjectInt64(ctx, w.ID, w.Data); err != nil && res.UserAuthWriteErr == nil {
				res.UserAuthWriteErr = err
			}
		}
		for _, uid := range ops.InvalidateUserAuths {
			if uid > 0 {
				if err := UsersAuth.DeleteObject(ctx, uid); err != nil && res.UserAuthInvalErr == nil {
					res.UserAuthInvalErr = err
				}
			}
		}
	}
	if SessionBlacklist != nil {
		for _, sb := range ops.SessionBlacklists {
			if err := SessionBlacklist.SetRawWithTTL(ctx, sb.Key, "revoked", sb.TTL); err != nil && res.SessionBlacklistErr == nil {
				res.SessionBlacklistErr = err
			}
		}
	}
	for _, item := range ops.EnqueueItems {
		if err := EnqueueDB(ctx, item.ID, item.PartitionKey, item.Entity, item.Action, item.Data, item.Target); err != nil && res.EnqueueErr == nil {
			res.EnqueueErr = err
		}
	}
	if ops.SteganoBanUserID > 0 && SteganoBanlist != nil && SteganoBanlist.IsReady() {
		res.SteganoBanErr = SteganoBanlist.SAdd(ctx, "global", strconv.FormatInt(ops.SteganoBanUserID, 10))
	}
	if BanEvasionIdentityBlacklist != nil && BanEvasionIdentityBlacklist.IsReady() {
		for _, add := range ops.BanSetAdds {
			if err := BanEvasionIdentityBlacklist.SAdd(ctx, add.SetKey, add.Member); err != nil && res.BanSetErr == nil {
				res.BanSetErr = err
			}
		}
		for _, sub := range ops.RecentSubnets {
			if err := BanEvasionIdentityBlacklist.SetRawWithTTL(ctx, sub.Key, "1", sub.TTL); err != nil && res.RecentSubnetErr == nil {
				res.RecentSubnetErr = err
			}
		}
	}
	if len(ops.TrustScorePayload) > 0 && ops.TrustScoreQueueKey != "" {
		if WorkerQueue != nil {
			res.TrustScoreErr = WorkerQueue.LPush(ctx, ops.TrustScoreQueueKey, ops.TrustScorePayload)
		} else {
			res.TrustScoreErr = ErrNotInitialized
		}
	}
	if len(ops.ModStatsWrites) > 0 {
		if ModeratorStats == nil {
			res.ModStatsErr = numan_error.New("ModeratorStats nil")
		} else {
			for _, w := range ops.ModStatsWrites {
				if err := ModeratorStats.SetObjectInt64(ctx, w.ID, w.Data); err != nil && res.ModStatsErr == nil {
					res.ModStatsErr = err
				}
			}
		}
	}
	if ops.TicketData != nil && ops.TicketReportID > 0 {
		if ModerationTickets == nil {
			res.TicketErr = numan_error.New("ModerationTickets nil")
		} else {
			res.TicketErr = ModerationTickets.SetObjectInt64(ctx, ops.TicketReportID, ops.TicketData)
		}
	}
	return res
}
