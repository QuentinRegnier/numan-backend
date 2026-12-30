package sync_service

import (
	"context"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// cachedInteractionSnapshot représente un artefact temporaire de snapshot cohérent à base_rev (NL-7 §11.4).
// Expire automatiquement après variables.InteractionSnapshotLeaseTTL ; n'est JAMAIS un stockage permanent.
type cachedInteractionSnapshot struct {
	userID     int64
	meta       sync_models.InteractionSnapshotMeta
	likedIDs   []string
	savedItems []sync_models.InteractionSavedSnapshotItem
}

var (
	snapshotStoreMu sync.RWMutex
	snapshotStore   = make(map[int64]cachedInteractionSnapshot)
)

// RequestInteractionSnapshot crée un snapshot cohérent des interactions de l'utilisateur à une révision R :
//   - Solution A (direct) si le volume <= InteractionSnapshotAsyncThreshold.
//   - Solution C (asynchrone) au-delà, sans maintenir de transaction PostgreSQL ouverte pendant le téléchargement.
func RequestInteractionSnapshot(ctx context.Context, callerID int64, _ sync_models.InteractionSnapshotRequestInput) (sync_models.InteractionSnapshotMeta, error) {
	if callerID <= 0 {
		return sync_models.InteractionSnapshotMeta{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}

	pruneExpiredSnapshots(domain.NowMillis())

	nowMs := domain.NowMillis()
	expiresMs := nowMs + variables.InteractionSnapshotLeaseTTL.Milliseconds()
	snapshotID := pkg.SafeGenerateID()

	var baseRev int64
	if l1Rev, found, err := redis.GetInteractionCurrentRevL1(ctx, callerID); err == nil && found {
		baseRev = l1Rev
	} else if pgInfra.ReadDB() != nil {
		if revs, ok, errPg := postgres.FuncGetUserDomainRevisions(ctx, callerID); errPg == nil && ok {
			baseRev = revs.InteractionsRev
		}
	}

	likedInt, savedItems, errLoad := postgres.FuncLoadUserInteractionSnapshotData(ctx, callerID)
	if errLoad != nil {
		return sync_models.InteractionSnapshotMeta{}, errLoad
	}

	likedStrs := make([]string, len(likedInt))
	for i, id := range likedInt {
		likedStrs[i] = strconv.FormatInt(id, 10)
	}

	total := len(likedStrs) + len(savedItems)
	mode := variables.SnapshotModeDirect
	if total > variables.InteractionSnapshotAsyncThreshold {
		mode = variables.SnapshotModeAsync
	}

	meta := sync_models.InteractionSnapshotMeta{
		SnapshotID:  snapshotID,
		BaseRev:     baseRev,
		Mode:        mode,
		Status:      variables.SnapshotStatusReady,
		TotalLikes:  len(likedStrs),
		TotalSaved:  len(savedItems),
		CreatedAtMs: nowMs,
		ExpiresAtMs: expiresMs,
	}

	if mode == variables.SnapshotModeAsync {
		meta.Status = variables.SnapshotStatusPending
		snapshotStoreMu.Lock()
		snapshotStore[snapshotID] = cachedInteractionSnapshot{userID: callerID, meta: meta}
		snapshotStoreMu.Unlock()

		// Finalisation en arrière-plan (aucune transaction PostgreSQL maintenue ouverte pendant le téléchargement)
		go func(id int64, uid int64, m sync_models.InteractionSnapshotMeta, likes []string, saved []sync_models.InteractionSavedSnapshotItem) {
			m.Status = variables.SnapshotStatusReady
			snapshotStoreMu.Lock()
			if cur, exists := snapshotStore[id]; exists && cur.userID == uid {
				snapshotStore[id] = cachedInteractionSnapshot{
					userID:     uid,
					meta:       m,
					likedIDs:   likes,
					savedItems: saved,
				}
			}
			snapshotStoreMu.Unlock()
		}(snapshotID, callerID, meta, likedStrs, savedItems)

		return meta, nil
	}

	snapshotStoreMu.Lock()
	snapshotStore[snapshotID] = cachedInteractionSnapshot{
		userID:     callerID,
		meta:       meta,
		likedIDs:   likedStrs,
		savedItems: savedItems,
	}
	snapshotStoreMu.Unlock()

	return meta, nil
}

// GetInteractionSnapshotStatus retourne l'état courant d'un snapshot appartenant à callerID.
func GetInteractionSnapshotStatus(_ context.Context, callerID int64, snapshotID int64) (sync_models.InteractionSnapshotMeta, error) {
	if callerID <= 0 || snapshotID <= 0 {
		return sync_models.InteractionSnapshotMeta{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Paramètres de snapshot invalides.", nil)
	}
	nowMs := domain.NowMillis()
	pruneExpiredSnapshots(nowMs)

	snapshotStoreMu.RLock()
	snap, ok := snapshotStore[snapshotID]
	snapshotStoreMu.RUnlock()
	if !ok {
		return sync_models.InteractionSnapshotMeta{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Snapshot introuvable ou expiré.", nil)
	}
	if snap.userID != callerID {
		return sync_models.InteractionSnapshotMeta{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé à ce snapshot.", nil)
	}
	return snap.meta, nil
}

// DownloadInteractionSnapshotPage retourne une page paginée d'un snapshot prêt appartenant à callerID.
func DownloadInteractionSnapshotPage(_ context.Context, callerID int64, in sync_models.InteractionSnapshotDownloadInput) (sync_models.InteractionSnapshotPageOutput, error) {
	if callerID <= 0 || in.SnapshotID <= 0 {
		return sync_models.InteractionSnapshotPageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Paramètres de téléchargement invalides.", nil)
	}
	nowMs := domain.NowMillis()
	pruneExpiredSnapshots(nowMs)

	snapshotStoreMu.RLock()
	snap, ok := snapshotStore[in.SnapshotID]
	snapshotStoreMu.RUnlock()
	if !ok {
		return sync_models.InteractionSnapshotPageOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Snapshot introuvable ou expiré.", nil)
	}
	if snap.userID != callerID {
		return sync_models.InteractionSnapshotPageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé à ce snapshot.", nil)
	}
	if snap.meta.Status != variables.SnapshotStatusReady {
		return sync_models.InteractionSnapshotPageOutput{}, numan_error.NewConflict(numan_error.CodeConflict, "Snapshot en cours de préparation.", nil)
	}

	limit := in.Limit
	if limit <= 0 || limit > variables.InteractionSnapshotPageSize {
		limit = variables.InteractionSnapshotPageSize
	}
	offset := in.Offset
	if offset < 0 {
		offset = 0
	}

	kind := in.Kind
	if kind == "" {
		kind = "likes"
	}

	out := sync_models.InteractionSnapshotPageOutput{
		SnapshotID: in.SnapshotID,
		BaseRev:    snap.meta.BaseRev,
		Kind:       kind,
		Offset:     offset,
	}

	switch kind {
	case "likes":
		if offset < len(snap.likedIDs) {
			end := offset + limit
			if end > len(snap.likedIDs) {
				end = len(snap.likedIDs)
			}
			out.LikedIDs = snap.likedIDs[offset:end]
			out.HasMore = end < len(snap.likedIDs)
		}
	case "saved":
		if offset < len(snap.savedItems) {
			end := offset + limit
			if end > len(snap.savedItems) {
				end = len(snap.savedItems)
			}
			out.SavedItems = snap.savedItems[offset:end]
			out.HasMore = end < len(snap.savedItems)
		}
	default:
		return sync_models.InteractionSnapshotPageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de snapshot invalide ('likes' ou 'saved').", nil)
	}

	return out, nil
}

func pruneExpiredSnapshots(nowMs int64) {
	snapshotStoreMu.Lock()
	for id, snap := range snapshotStore {
		if snap.meta.ExpiresAtMs > 0 && snap.meta.ExpiresAtMs <= nowMs {
			delete(snapshotStore, id)
		}
	}
	snapshotStoreMu.Unlock()
}
