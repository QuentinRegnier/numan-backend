package sync_service

import (
	"context"
	"sort"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// SyncInteractionsDelta récupère une plage STRICTEMENT CONTIGUË d'événements d'interactions
// dans l'ordre Redis Core FIFO -> MongoDB L2 -> PostgreSQL L3 (NL-7 §9 & §10).
//
// Garanties :
//   - Combine les sources lorsque leurs plages sont contiguës (ex: Mongo 15121..15124 + Redis 15124..15126).
//   - Ne déclare JAMAIS une synchronisation complète s'il manque la moindre révision entière.
//   - Si le curseur de l'appareil est invalidé ou trop ancien, ou si un trou persiste après
//     consultation des 3 tiers, retourne `snapshot_required: true` sans avancer la cible.
func SyncInteractionsDelta(ctx context.Context, callerID int64, input sync_models.InteractionDeltaInput) (sync_models.InteractionDeltaOutput, error) {
	if callerID <= 0 {
		return sync_models.InteractionDeltaOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return sync_models.InteractionDeltaOutput{}, err
	}

	limit := input.Limit
	if limit <= 0 {
		limit = variables.InteractionDeltaDefaultPageSize
	}

	// 1. Vérification du curseur appareil (si invalidé -> snapshot complet obligatoire)
	if input.DeviceID != "" && pgInfra.ReadDB() != nil {
		_, lastSeen, invalidated, found, errCur := postgres.FuncGetDeviceSyncCursor(ctx, callerID, input.DeviceID)
		if errCur != nil {
			numan_log.Warn(ctx).Err(errCur).Dep(numan_log.DepPostgres).TargetUserID(callerID).Msg("interaction_device_cursor_read_failed")
		} else if found {
			cutoff := domain.NowMillis() - variables.InteractionDeviceInactivityTTL.Milliseconds()
			if invalidated || (lastSeen > 0 && lastSeen < cutoff) {
				return sync_models.InteractionDeltaOutput{
					Success:          true,
					FromRev:          input.AfterRev,
					ToRev:            input.AfterRev,
					SnapshotRequired: true,
					Events:           []sync_models.InteractionEvent{},
				}, nil
			}
		}
	}

	// 2. Détermination de la révision cible cohérente (borne supérieure de la session de sync)
	targetRev := input.TargetRev
	if targetRev == 0 {
		if l1Rev, found, err := redis.GetInteractionCurrentRevL1(ctx, callerID); err == nil && found {
			targetRev = l1Rev
		} else if pgInfra.ReadDB() != nil {
			if revs, ok, errPg := postgres.FuncGetUserDomainRevisions(ctx, callerID); errPg == nil && ok {
				targetRev = revs.InteractionsRev
			}
		}
	}

	if targetRev <= input.AfterRev {
		return sync_models.InteractionDeltaOutput{
			Success:   true,
			FromRev:   input.AfterRev,
			ToRev:     input.AfterRev,
			TargetRev: targetRev,
			HasMore:   false,
			Events:    []sync_models.InteractionEvent{},
		}, nil
	}

	pageEnd := targetRev
	if pageEnd-input.AfterRev > int64(limit) {
		pageEnd = input.AfterRev + int64(limit)
	}

	// 3. Collecte multi-niveaux avec combinaison des plages contiguës :
	//    Redis Core -> MongoDB L2 -> PostgreSQL L3
	byRev := make(map[int64]sync_models.InteractionEvent, int(pageEnd-input.AfterRev))
	sourcesUsed := make([]string, 0, 3)

	// 3a. Redis Core FIFO
	if l1Events, errL1 := redis.LoadInteractionEventsRangeL1(ctx, callerID, input.AfterRev, pageEnd, int64(limit)); errL1 == nil && len(l1Events) > 0 {
		for _, ev := range l1Events {
			if ev.Rev > input.AfterRev && ev.Rev <= pageEnd {
				byRev[ev.Rev] = ev
			}
		}
		sourcesUsed = append(sourcesUsed, "redis")
	}

	// 3b. Vérifie la continuité : s'il manque ne serait-ce qu'1 révision, consulte MongoDB L2
	if !isRangeContiguous(byRev, input.AfterRev, pageEnd) {
		if l2Events, errL2 := mongo.MongoLoadInteractionEventsRange(ctx, callerID, input.AfterRev, pageEnd, int64(limit)); errL2 == nil && len(l2Events) > 0 {
			added := false
			for _, ev := range l2Events {
				if ev.Rev > input.AfterRev && ev.Rev <= pageEnd {
					if _, exists := byRev[ev.Rev]; !exists {
						byRev[ev.Rev] = ev
						added = true
					}
				}
			}
			if added {
				sourcesUsed = append(sourcesUsed, "mongo")
			}
		}
	}

	// 3c. Si un trou persiste encore après Redis + MongoDB, complète depuis PostgreSQL L3
	if !isRangeContiguous(byRev, input.AfterRev, pageEnd) {
		if l3Events, errL3 := postgres.FuncLoadInteractionEventsRange(ctx, callerID, input.AfterRev, pageEnd, limit); errL3 != nil {
			return sync_models.InteractionDeltaOutput{}, errL3
		} else if len(l3Events) > 0 {
			added := false
			for _, ev := range l3Events {
				if ev.Rev > input.AfterRev && ev.Rev <= pageEnd {
					if _, exists := byRev[ev.Rev]; !exists {
						byRev[ev.Rev] = ev
						added = true
					}
				}
			}
			if added {
				sourcesUsed = append(sourcesUsed, "postgres")
			}
		}
	}

	// 4. Vérification finale STRICTE de continuité (NL-7 §7.4 & §9.3) :
	//    un trou irrésolu interdit de déclarer la synchronisation complète et impose un snapshot.
	if !isRangeContiguous(byRev, input.AfterRev, pageEnd) {
		numan_log.Warn(ctx).
			TargetUserID(callerID).
			Int64("after_rev", input.AfterRev).
			Int64("page_end", pageEnd).
			Int("found_count", len(byRev)).
			Msg("interaction_delta_gap_detected_snapshot_required")
		return sync_models.InteractionDeltaOutput{
			Success:          true,
			FromRev:          input.AfterRev,
			ToRev:            input.AfterRev,
			TargetRev:        targetRev,
			HasMore:          false,
			SnapshotRequired: true,
			SourcesUsed:      sourcesUsed,
			Events:           []sync_models.InteractionEvent{},
		}, nil
	}

	events := make([]sync_models.InteractionEvent, 0, len(byRev))
	for _, ev := range byRev {
		events = append(events, ev)
	}
	sort.Slice(events, func(i, j int) bool {
		return events[i].Rev < events[j].Rev
	})

	return sync_models.InteractionDeltaOutput{
		Success:     true,
		FromRev:     input.AfterRev,
		ToRev:       pageEnd,
		TargetRev:   targetRev,
		HasMore:     pageEnd < targetRev,
		SourcesUsed: sourcesUsed,
		Events:      events,
	}, nil
}

// isRangeContiguous vérifie que CHAQUE révision entière dans (afterRev, pageEnd] est présente.
func isRangeContiguous(byRev map[int64]sync_models.InteractionEvent, afterRev, pageEnd int64) bool {
	if pageEnd <= afterRev {
		return true
	}
	expected := int(pageEnd - afterRev)
	if len(byRev) < expected {
		return false
	}
	for r := afterRev + 1; r <= pageEnd; r++ {
		if _, ok := byRev[r]; !ok {
			return false
		}
	}
	return true
}

// AckInteractionsSync enregistre la dernière révision durablement appliquée par un appareil unique.
func AckInteractionsSync(ctx context.Context, callerID int64, input sync_models.InteractionAckInput) (sync_models.InteractionAckOutput, error) {
	if callerID <= 0 {
		return sync_models.InteractionAckOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return sync_models.InteractionAckOutput{}, err
	}
	nowMs := domain.NowMillis()
	acked, invalidated, err := postgres.FuncUpsertDeviceSyncCursor(ctx, callerID, input.DeviceID, input.AppliedRev, nowMs)
	if err != nil {
		return sync_models.InteractionAckOutput{}, err
	}
	return sync_models.InteractionAckOutput{
		Success:      true,
		DeviceID:     input.DeviceID,
		LastAckedRev: acked,
		Invalidated:  invalidated,
	}, nil
}

// RegisterInteractionDevice initialise le curseur d'un nouvel appareil.
func RegisterInteractionDevice(ctx context.Context, callerID int64, input sync_models.InteractionDeviceInput) (sync_models.InteractionAckOutput, error) {
	if callerID <= 0 {
		return sync_models.InteractionAckOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return sync_models.InteractionAckOutput{}, err
	}
	nowMs := domain.NowMillis()
	acked, invalidated, err := postgres.FuncUpsertDeviceSyncCursor(ctx, callerID, input.DeviceID, 0, nowMs)
	if err != nil {
		return sync_models.InteractionAckOutput{}, err
	}
	return sync_models.InteractionAckOutput{
		Success:      true,
		DeviceID:     input.DeviceID,
		LastAckedRev: acked,
		Invalidated:  invalidated,
	}, nil
}

// InvalidateInteractionDevice force un snapshot complet pour cet appareil au prochain démarrage.
func InvalidateInteractionDevice(ctx context.Context, callerID int64, input sync_models.InteractionDeviceInput) error {
	if callerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return err
	}
	return postgres.FuncInvalidateDeviceSyncCursor(ctx, callerID, input.DeviceID, domain.NowMillis())
}
