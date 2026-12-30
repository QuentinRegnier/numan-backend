package cache_service

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/realtime_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
)

// Noms canoniques des 6 domaines de révision Numan (NL-11).
const (
	DomainRevProfile      = "profile"
	DomainRevSettings     = "settings"
	DomainRevPermissions  = "permissions"
	DomainRevInteractions = "interactions"
	DomainRevConvMeta     = "conv_meta"
	DomainRevConvMembers  = "conv_members"
	DomainRevConvDeleted  = "conv_deleted"
)

func userRevScopeKey(userID int64) string {
	return "user:" + strconv.FormatInt(userID, 10)
}

func convRevScopeKey(convID int64) string {
	return "conv:" + strconv.FormatInt(convID, 10)
}

// GetUserDomainRevisionsCascade résout les 4 révisions logiques d'un utilisateur :
// L1 Tier 1 Core (TTL=0) -> fallback PostgreSQL L3 (source durable, jamais réinitialisée à 0) + CAS L1 heal.
func GetUserDomainRevisionsCascade(ctx context.Context, userID int64) postgres.UserDomainRevisions {
	defaults := postgres.UserDomainRevisions{
		ProfileRev:      1,
		SettingsRev:     1,
		PermissionsRev:  1,
		InteractionsRev: 1,
	}
	if userID <= 0 {
		return defaults
	}

	scope := userRevScopeKey(userID)
	if redis.DomainRevisions != nil && redis.DomainRevisions.IsReady() {
		raw, err := redis.DomainRevisions.HGetAll(ctx, scope)
		if err == nil && len(raw) >= 4 {
			var out postgres.UserDomainRevisions
			out.ProfileRev = parseRevOrDefault(raw[DomainRevProfile], 1)
			out.SettingsRev = parseRevOrDefault(raw[DomainRevSettings], 1)
			out.PermissionsRev = parseRevOrDefault(raw[DomainRevPermissions], 1)
			out.InteractionsRev = parseRevOrDefault(raw[DomainRevInteractions], 1)
			return out
		}
	}

	// Cache miss / éviction L1 : reconstruction autoritaire depuis PostgreSQL L3 (jamais remise à 0 !)
	if pgInfra.ReadDB() != nil {
		pgRevs, found, errPg := postgres.FuncGetUserDomainRevisions(ctx, userID)
		if errPg == nil && found {
			syncUserRevsToL1CAS(ctx, userID, pgRevs)
			return pgRevs
		}
	}
	return defaults
}

// BumpUserDomainRevision incrémente de manière durable (PostgreSQL L3) puis atomiquement monotone (Redis L1 CAS)
// la révision logique d'un domaine utilisateur, et émet un événement WebSocket `revision.updated` (`mode: "notify"`)
// afin que tous les autres appareils et les changements admin soient immédiatement détectés (NL-11).
func BumpUserDomainRevision(ctx context.Context, userID int64, domainName string, actorSource string) (int64, int64) {
	if userID <= 0 {
		return 1, 1
	}
	nowMs := domain.NowMillis()
	scope := userRevScopeKey(userID)

	var prevRev, newRev int64
	if pgInfra.WriteDB() != nil {
		p, n, errPg := postgres.FuncBumpUserDomainRevision(ctx, userID, domainName, nowMs)
		if errPg == nil && n > 0 {
			prevRev, newRev = p, n
			_, _ = redis.CASSetDomainRevisionL1(ctx, scope, domainName, newRev)
		} else if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).TargetUserID(userID).Str("domain", domainName).Msg("user_domain_revision_pg_bump_failed")
			prevRev, newRev, _ = redis.IncrDomainRevisionWithFloorL1(ctx, scope, domainName, 1)
		}
	} else {
		prevRev, newRev, _ = redis.IncrDomainRevisionWithFloorL1(ctx, scope, domainName, 1)
	}

	// Notification multi-appareils / changements admin en mode `notify` (non bloquant ; HTTP sync rattrape tout raté)
	_ = realtime_service.DistributeNotifyToUsers(
		ctx,
		realtime_models.EventRevisionUpdated,
		domainName,
		userID,
		newRev,
		prevRev,
		map[string]any{"source": actorSource},
		[]int64{userID},
	)
	return prevRev, newRev
}

// GetConvDomainRevisionsCascade résout les révisions d'une conversation (L1 Core -> PG L3 durable + CAS heal).
func GetConvDomainRevisionsCascade(ctx context.Context, convID int64) postgres.ConvDomainRevisions {
	defaults := postgres.ConvDomainRevisions{
		ConvMetaRev:    1,
		ConvMembersRev: 1,
		PreviewRev:     1,
	}
	if convID <= 0 {
		return defaults
	}

	scope := convRevScopeKey(convID)
	if redis.DomainRevisions != nil && redis.DomainRevisions.IsReady() {
		raw, err := redis.DomainRevisions.HGetAll(ctx, scope)
		if err == nil && len(raw) >= 2 {
			out := postgres.ConvDomainRevisions{
				ConvMetaRev:    parseRevOrDefault(raw[DomainRevConvMeta], 1),
				ConvMembersRev: parseRevOrDefault(raw[DomainRevConvMembers], 1),
				PreviewRev:     parseRevOrDefault(raw["preview_rev"], 1),
				DeletedAt:      parseRevOrDefault(raw["deleted_at"], 0),
			}
			if rawIDs := strings.TrimSpace(raw["preview_member_ids"]); rawIDs != "" {
				out.PreviewMemberIDs = parseCSVInt64(rawIDs)
			}
			return out
		}
	}

	if pgInfra.ReadDB() != nil {
		pgRevs, found, errPg := postgres.FuncGetConvDomainRevisions(ctx, convID)
		if errPg == nil && found {
			syncConvRevsToL1CAS(ctx, convID, pgRevs)
			return pgRevs
		}
	}
	return defaults
}

// BumpConvDomainRevision incrémente la révision de métadonnées/membres/suppression d'une conversation (L3 -> L1 CAS -> WS notify).
func BumpConvDomainRevision(ctx context.Context, convID int64, domainName string, targetUserIDs []int64) (int64, int64) {
	if convID <= 0 {
		return 1, 1
	}
	nowMs := domain.NowMillis()
	scope := convRevScopeKey(convID)

	var prevRev, newRev int64
	if pgInfra.WriteDB() != nil {
		p, n, errPg := postgres.FuncBumpConvDomainRevision(ctx, convID, domainName, nowMs)
		if errPg == nil && n > 0 {
			prevRev, newRev = p, n
			field := domainName
			if domainName == DomainRevConvDeleted {
				field = DomainRevConvMeta
				_, _ = redis.CASSetDomainRevisionL1(ctx, scope, "deleted_at", nowMs)
			}
			_, _ = redis.CASSetDomainRevisionL1(ctx, scope, field, newRev)
		} else {
			prevRev, newRev, _ = redis.IncrDomainRevisionWithFloorL1(ctx, scope, domainName, 1)
		}
	} else {
		field := domainName
		if domainName == DomainRevConvDeleted {
			field = DomainRevConvMeta
			_, _ = redis.CASSetDomainRevisionL1(ctx, scope, "deleted_at", nowMs)
		}
		prevRev, newRev, _ = redis.IncrDomainRevisionWithFloorL1(ctx, scope, field, 1)
	}

	if len(targetUserIDs) > 0 {
		wsDom := realtime_models.WSDomainConversations
		if domainName == DomainRevConvMembers {
			wsDom = realtime_models.WSDomainMembers
		}
		_ = realtime_service.DistributeNotifyToUsers(
			ctx,
			realtime_models.EventRevisionUpdated,
			wsDom,
			convID,
			newRev,
			prevRev,
			map[string]any{"deleted": domainName == DomainRevConvDeleted},
			targetUserIDs,
		)
	}
	return prevRev, newRev
}

// GetConvAvatarPreviewL1 lit l'aperçu déterministe (<= 4 membres) stocké en L1 Tier 1 Core.
func GetConvAvatarPreviewL1(ctx context.Context, convID int64) ([]int64, bool) {
	if convID <= 0 || redis.ConvAvatarPreview == nil || !redis.ConvAvatarPreview.IsReady() {
		return nil, false
	}
	raw, err := redis.ConvAvatarPreview.HGet(ctx, convID, "member_ids")
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, false
	}
	return parseCSVInt64(raw), true
}

// SetConvAvatarPreview persiste la sélection déterministe des <= 4 membres d'aperçu en L1 Core (et L3 si disponible)
// et incrémente `preview_rev` uniquement si la sélection change effectivement (NL-11).
func SetConvAvatarPreview(ctx context.Context, convID int64, memberIDs []int64) int64 {
	if convID <= 0 {
		return 1
	}
	if len(memberIDs) > 4 {
		memberIDs = memberIDs[:4]
	}
	csv := formatCSVInt64(memberIDs)
	nowMs := domain.NowMillis()

	var previewRev int64 = 1
	if pgInfra.WriteDB() != nil {
		if r, errPg := postgres.FuncSetConvAvatarPreview(ctx, convID, memberIDs, nowMs); errPg == nil && r > 0 {
			previewRev = r
		}
	}
	if redis.ConvAvatarPreview != nil && redis.ConvAvatarPreview.IsReady() {
		prevCSV, _ := redis.ConvAvatarPreview.HGet(ctx, convID, "member_ids")
		if prevCSV != csv {
			if pgInfra.WriteDB() == nil {
				_, previewRev, _ = redis.IncrDomainRevisionWithFloorL1(ctx, convRevScopeKey(convID), "preview_rev", 1)
			}
			_ = redis.ConvAvatarPreview.HSet(ctx, convID, "member_ids", csv, "preview_rev", previewRev)
		}
	}
	_, _ = redis.CASSetDomainRevisionL1(ctx, convRevScopeKey(convID), "preview_rev", previewRev)
	return previewRev
}

// InvalidateConvAvatarPreview invalide explicitement l'aperçu en cache lorsqu'un événement métier pertinent
// survient (ajout/départ/exclusion/ban de membre ou changement d'avatar) (NL-11).
func InvalidateConvAvatarPreview(ctx context.Context, convID int64) {
	if convID <= 0 || redis.ConvAvatarPreview == nil || !redis.ConvAvatarPreview.IsReady() {
		return
	}
	_ = redis.ConvAvatarPreview.HDel(ctx, convID, "member_ids")
}

func syncUserRevsToL1CAS(ctx context.Context, userID int64, revs postgres.UserDomainRevisions) {
	scope := userRevScopeKey(userID)
	_, _ = redis.CASSetDomainRevisionL1(ctx, scope, DomainRevProfile, revs.ProfileRev)
	_, _ = redis.CASSetDomainRevisionL1(ctx, scope, DomainRevSettings, revs.SettingsRev)
	_, _ = redis.CASSetDomainRevisionL1(ctx, scope, DomainRevPermissions, revs.PermissionsRev)
	_, _ = redis.CASSetDomainRevisionL1(ctx, scope, DomainRevInteractions, revs.InteractionsRev)
}

func syncConvRevsToL1CAS(ctx context.Context, convID int64, revs postgres.ConvDomainRevisions) {
	scope := convRevScopeKey(convID)
	_, _ = redis.CASSetDomainRevisionL1(ctx, scope, DomainRevConvMeta, revs.ConvMetaRev)
	_, _ = redis.CASSetDomainRevisionL1(ctx, scope, DomainRevConvMembers, revs.ConvMembersRev)
	_, _ = redis.CASSetDomainRevisionL1(ctx, scope, "preview_rev", revs.PreviewRev)
	if revs.DeletedAt > 0 {
		_, _ = redis.CASSetDomainRevisionL1(ctx, scope, "deleted_at", revs.DeletedAt)
	}
}

func parseRevOrDefault(raw string, def int64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && v >= 0 {
		return v
	}
	return def
}

func formatCSVInt64(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	return b.String()
}

func parseCSVInt64(raw string) []int64 {
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		if v, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64); err == nil && v > 0 {
			out = append(out, v)
		}
	}
	return out
}

// FormatRevisionDebug fournit une chaîne concise pour la télémétrie structurée.
func FormatRevisionDebug(domainName string, prevRev, newRev int64) string {
	return fmt.Sprintf("%s:%d->%d", domainName, prevRev, newRev)
}
