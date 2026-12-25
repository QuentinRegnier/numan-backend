package map_service

import (
	"context"
	"fmt"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MUTATIONS ADMINISTRATEUR DES POINTS D'INTÉRÊT (WRITE-BEHIND)
// ############################################################################

// ImportPOIsService importe un lot de Points d'Intérêt en masse (Admin).
// Met à jour de manière synchrone l'Object Cache Redis L1 et l'index spatial GEO L1,
// puis ordonnance la persistance asynchrone vers PostgreSQL L3 (`TargetPostgres`).
func ImportPOIsService(
	ctx context.Context,
	adminID int64,
	input map_models.ImportPOIsInput,
) (map_models.ImportPOIsOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by map_models.ImportPOIsInput.Validate; propagate it without wrapping again.
		return map_models.ImportPOIsOutput{}, err
	}

	payloads, ids, err := buildAndValidatePOIPayloads(input.POIs)
	if err != nil {
		// Error already wrapped by buildAndValidatePOIPayloads; propagate it without wrapping again.
		return map_models.ImportPOIsOutput{}, err
	}

	// 1. Écriture synchrone L1 (Object Cache + GEO Index)
	if errCache := object_cache_service.SetPOIsBatchInObjectCache(ctx, payloads); errCache != nil {
		// Error already wrapped by object_cache_service.SetPOIsBatchInObjectCache; propagate it without wrapping again.
		return map_models.ImportPOIsOutput{}, errCache
	}

	// 2. Ordonnancement Write-Behind vers PostgreSQL L3 (sans MongoDB L2) en un seul pipeline
	enqueueItems := make([]redis.EnqueueItem, 0, len(payloads))
	for i := range payloads {
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           payloads[i].ID,
			PartitionKey: payloads[i].ID,
			Entity:       redis.EntityPOI,
			Action:       redis.ActionCreate,
			Data:         payloads[i],
			Target:       redis.TargetPostgres,
		})
	}
	if errQ := redis.EnqueueDBBatch(ctx, enqueueItems); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Action(numan_log.ActionCreate).Count(len(payloads)).Msg("poi_import_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return map_models.ImportPOIsOutput{}, errQ
	}

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		Action(numan_log.ActionCreate).
		Count(len(payloads)).
		Msg("pois_bulk_imported")

	views := BuildPOIViewsBatch(ctx, payloads, adminID)
	return map_models.ImportPOIsOutput{
		ImportedCount: len(payloads),
		POIIDs:        ids,
		POIs:          views,
	}, nil
}

// SetPOIsService crée un ou plusieurs Points d'Intérêt (Admin).
// Met à jour de manière synchrone l'Object Cache Redis L1 et l'index spatial GEO L1,
// puis publie les événements de création vers PostgreSQL L3 (`TargetPostgres`).
func SetPOIsService(
	ctx context.Context,
	adminID int64,
	input map_models.SetPOIInput,
) (map_models.SetPOIOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by map_models.SetPOIInput.Validate; propagate it without wrapping again.
		return map_models.SetPOIOutput{}, err
	}

	payloads, ids, err := buildAndValidatePOIPayloads(input.NormalizeItems())
	if err != nil {
		// Error already wrapped by buildAndValidatePOIPayloads; propagate it without wrapping again.
		return map_models.SetPOIOutput{}, err
	}

	// 1. Écriture synchrone L1 (Object Cache + GEO Index)
	if errCache := object_cache_service.SetPOIsBatchInObjectCache(ctx, payloads); errCache != nil {
		// Error already wrapped by object_cache_service.SetPOIsBatchInObjectCache; propagate it without wrapping again.
		return map_models.SetPOIOutput{}, errCache
	}

	// 2. Ordonnancement Write-Behind vers PostgreSQL L3 + LCEN en un seul pipeline
	enqueueItems := make([]redis.EnqueueItem, 0, len(payloads)*2)
	lcenLabels := make([]string, 0, len(payloads))
	for i := range payloads {
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           payloads[i].ID,
			PartitionKey: payloads[i].ID,
			Entity:       redis.EntityPOI,
			Action:       redis.ActionCreate,
			Data:         payloads[i],
			Target:       redis.TargetPostgres,
		})
		if lcenItem, label, ok := compliance_service.BuildLCENEnqueueItem(ctx, adminID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityPOI, payloads[i].ID); ok {
			enqueueItems = append(enqueueItems, lcenItem)
			lcenLabels = append(lcenLabels, label)
		}
	}
	if errQ := redis.EnqueueDBBatch(ctx, enqueueItems); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Action(numan_log.ActionCreate).Count(len(payloads)).Msg("poi_create_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return map_models.SetPOIOutput{}, errQ
	}
	for _, label := range lcenLabels {
		compliance_service.RecordLCENMetric(label)
	}

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		Action(numan_log.ActionCreate).
		Count(len(payloads)).
		Msg("pois_created")

	views := BuildPOIViewsBatch(ctx, payloads, adminID)
	return map_models.SetPOIOutput{
		CreatedCount: len(payloads),
		POIIDs:       ids,
		POIs:         views,
	}, nil
}

// UpdatePOIsService met à jour un ou plusieurs Points d'Intérêt existants (Admin).
// Réhydrate depuis PostgreSQL L3 si un POI est absent de L1, applique les modifications partielles,
// revalide l'entité complète, met à jour l'Object Cache + GEO Index L1, et publie `ActionUpdate` vers PostgreSQL L3.
func UpdatePOIsService(
	ctx context.Context,
	adminID int64,
	input map_models.UpdatePOIInput,
) (map_models.UpdatePOIOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by map_models.UpdatePOIInput.Validate; propagate it without wrapping again.
		return map_models.UpdatePOIOutput{}, err
	}

	items := input.NormalizeItems()
	targetIDs := make([]int64, 0, len(items))
	for _, item := range items {
		targetIDs = append(targetIDs, item.ID)
	}

	// Récupération de l'état actuel depuis L1 (et fallback L3 pour les misses)
	existingMap, missingIDs, errCache := object_cache_service.GetPOIsBatchFromObjectCache(ctx, targetIDs)
	if errCache != nil {
		// Error already wrapped by object_cache_service.GetPOIsBatchFromObjectCache; propagate it without wrapping again.
		return map_models.UpdatePOIOutput{}, errCache
	}
	if len(missingIDs) > 0 {
		l3POIs, errL3 := postgres.FuncGetPOIsByIDs(ctx, missingIDs)
		if errL3 != nil {
			numan_log.Warn(ctx).Err(errL3).Dep(numan_log.DepPostgres).Count(len(missingIDs)).Msg("poi_update_l3_rehydrate_failed")
		} else {
			for _, p := range l3POIs {
				existingMap[p.ID] = p
			}
		}
	}

	now := domain.NowMillis()
	updatedPayloads := make([]map_models.POIPayload, 0, len(items))
	updatedIDs := make([]int64, 0, len(items))

	for _, patch := range items {
		current, exists := existingMap[patch.ID]
		if !exists || current.Visibility < variables.POIVisibilityPublic {
			return map_models.UpdatePOIOutput{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				fmt.Sprintf("Le point d'intérêt %d est introuvable.", patch.ID),
				nil,
			)
		}

		if patch.Type != nil {
			current.Type = *patch.Type
		}
		if patch.Title != nil {
			current.Title = strings.TrimSpace(*patch.Title)
		}
		if patch.Description != nil {
			current.Description = strings.TrimSpace(*patch.Description)
		}
		if patch.Latitude != nil {
			current.Latitude = *patch.Latitude
		}
		if patch.Longitude != nil {
			current.Longitude = *patch.Longitude
		}
		if patch.Address != nil {
			current.Address = strings.TrimSpace(*patch.Address)
		}
		if patch.Phone != nil {
			current.Phone = strings.TrimSpace(*patch.Phone)
		}
		if patch.Website != nil {
			current.Website = strings.TrimSpace(*patch.Website)
		}
		if patch.Rating != nil {
			current.Rating = *patch.Rating
		}
		if patch.CommentCount != nil {
			current.CommentCount = *patch.CommentCount
		}
		if patch.MediaIDs != nil {
			if len(*patch.MediaIDs) == 0 {
				current.MediaIDs = []int64{}
			} else {
				current.MediaIDs = append([]int64(nil), (*patch.MediaIDs)...)
			}
		}
		if patch.GoogleMapsLink != nil {
			current.GoogleMapsLink = strings.TrimSpace(*patch.GoogleMapsLink)
		}
		if patch.AppleMapsLink != nil {
			current.AppleMapsLink = strings.TrimSpace(*patch.AppleMapsLink)
		}
		current.UpdatedAt = now

		if errVal := current.Validate(); errVal != nil {
			// Error already wrapped by map_models.POIPayload.Validate; propagate it without wrapping again.
			return map_models.UpdatePOIOutput{}, errVal
		}

		updatedPayloads = append(updatedPayloads, current)
		updatedIDs = append(updatedIDs, current.ID)
	}

	// 1. Mise à jour synchrone L1 (Object Cache + GEOADD qui déplace automatiquement les coordonnées)
	if errSet := object_cache_service.SetPOIsBatchInObjectCache(ctx, updatedPayloads); errSet != nil {
		// Error already wrapped by object_cache_service.SetPOIsBatchInObjectCache; propagate it without wrapping again.
		return map_models.UpdatePOIOutput{}, errSet
	}

	// 2. Ordonnancement Write-Behind vers PostgreSQL L3 en un seul pipeline
	enqueueItems := make([]redis.EnqueueItem, 0, len(updatedPayloads))
	for i := range updatedPayloads {
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           updatedPayloads[i].ID,
			PartitionKey: updatedPayloads[i].ID,
			Entity:       redis.EntityPOI,
			Action:       redis.ActionUpdate,
			Data:         updatedPayloads[i],
			Target:       redis.TargetPostgres,
		})
	}
	if errQ := redis.EnqueueDBBatch(ctx, enqueueItems); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Count(len(updatedPayloads)).Msg("poi_update_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return map_models.UpdatePOIOutput{}, errQ
	}

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		Action(numan_log.ActionUpdate).
		Count(len(updatedPayloads)).
		Msg("pois_updated")

	views := BuildPOIViewsBatch(ctx, updatedPayloads, adminID)
	return map_models.UpdatePOIOutput{
		UpdatedCount: len(updatedPayloads),
		POIIDs:       updatedIDs,
		POIs:         views,
	}, nil
}

// DeletePOIsService effectue une suppression logique (Soft Delete) d'un ou plusieurs Points d'Intérêt (`[]POI_IDs`) (Admin).
// Purge de manière synchrone l'Object Cache Redis L1, l'index spatial GEO L1 (`ZREM`) et le cache des avis associés,
// puis ordonnance la suppression logique asynchrone en PostgreSQL L3 (`TargetPostgres`, `visibility = -1`) pour conservation légale.
func DeletePOIsService(
	ctx context.Context,
	adminID int64,
	input map_models.DeletePOIInput,
) (map_models.DeletePOIOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by map_models.DeletePOIInput.Validate; propagate it without wrapping again.
		return map_models.DeletePOIOutput{}, err
	}

	uniqueIDs := make([]int64, 0, len(input.POIIDs))
	seen := make(map[int64]struct{}, len(input.POIIDs))
	for _, id := range input.POIIDs {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			uniqueIDs = append(uniqueIDs, id)
		}
	}

	// 1. Purge synchrone L1 (Object Cache + GEO ZREM + ZSET des avis associés)
	if errDel := object_cache_service.DeletePOIsFromObjectCache(ctx, uniqueIDs); errDel != nil {
		// Error already wrapped by object_cache_service.DeletePOIsFromObjectCache; propagate it without wrapping again.
		return map_models.DeletePOIOutput{}, errDel
	}
	for _, id := range uniqueIDs {
		object_cache_service.PurgePOIReviewsFromL1(ctx, id)
	}

	// 2. Ordonnancement Write-Behind Soft Delete vers PostgreSQL L3 + LCEN en un seul pipeline
	now := domain.NowMillis()
	enqueueItems := make([]redis.EnqueueItem, 0, len(uniqueIDs)*2)
	lcenLabels := make([]string, 0, len(uniqueIDs))
	for _, id := range uniqueIDs {
		delPayload := poiSoftDeletePayload{
			ID:         id,
			Visibility: variables.POIVisibilitySoftDeleted,
			UpdatedAt:  now,
		}
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           id,
			PartitionKey: id,
			Entity:       redis.EntityPOI,
			Action:       redis.ActionDelete,
			Data:         delPayload,
			Target:       redis.TargetPostgres,
		})
		if lcenItem, label, ok := compliance_service.BuildLCENEnqueueItem(ctx, adminID, 0, compliance_models.LCENActionDelete, compliance_models.LCENEntityPOI, id); ok {
			enqueueItems = append(enqueueItems, lcenItem)
			lcenLabels = append(lcenLabels, label)
		}
	}
	if errQ := redis.EnqueueDBBatch(ctx, enqueueItems); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Action(numan_log.ActionSoftDelete).Count(len(uniqueIDs)).Msg("poi_soft_delete_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return map_models.DeletePOIOutput{}, errQ
	}
	for _, label := range lcenLabels {
		compliance_service.RecordLCENMetric(label)
	}

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		Action(numan_log.ActionSoftDelete).
		Count(len(uniqueIDs)).
		Msg("pois_soft_deleted")

	return map_models.DeletePOIOutput{
		DeletedCount: len(uniqueIDs),
		POIIDs:       uniqueIDs,
	}, nil
}

type poiSoftDeletePayload struct {
	ID         int64 `json:"id"`
	Visibility int   `json:"visibility"`
	UpdatedAt  int64 `json:"updated_at"`
}

func buildAndValidatePOIPayloads(items []map_models.CreatePOIItemInput) ([]map_models.POIPayload, []int64, error) {
	now := domain.NowMillis()
	payloads := make([]map_models.POIPayload, 0, len(items))
	ids := make([]int64, 0, len(items))
	seenIDs := make(map[int64]struct{}, len(items))

	for _, item := range items {
		poiID := item.ID
		if poiID < 0 {
			return nil, nil, numan_error.NewBadRequest(
				numan_error.CodeInvalidPayload,
				"L'identifiant d'un point d'intérêt ne peut pas être négatif.",
				nil,
			)
		}
		if poiID == 0 {
			poiID = pkg.GenerateID()
		}
		if _, dup := seenIDs[poiID]; dup {
			return nil, nil, numan_error.NewBadRequest(
				numan_error.CodeInvalidPayload,
				fmt.Sprintf("L'identifiant de point d'intérêt %d est présent en doublon dans le lot.", poiID),
				nil,
			)
		}
		seenIDs[poiID] = struct{}{}

		mediaIDs := item.MediaIDs
		if mediaIDs == nil {
			mediaIDs = []int64{}
		} else {
			mediaIDs = append([]int64(nil), item.MediaIDs...)
		}

		p := map_models.POIPayload{
			ID:             poiID,
			Type:           item.Type,
			Title:          strings.TrimSpace(item.Title),
			Description:    strings.TrimSpace(item.Description),
			Latitude:       item.Latitude,
			Longitude:      item.Longitude,
			Address:        strings.TrimSpace(item.Address),
			Phone:          strings.TrimSpace(item.Phone),
			Website:        strings.TrimSpace(item.Website),
			Rating:         item.Rating,
			CommentCount:   item.CommentCount,
			MediaIDs:       mediaIDs,
			GoogleMapsLink: strings.TrimSpace(item.GoogleMapsLink),
			AppleMapsLink:  strings.TrimSpace(item.AppleMapsLink),
			Visibility:     variables.POIVisibilityPublic,
			CreatedAt:      now,
			UpdatedAt:      now,
		}

		if err := p.Validate(); err != nil {
			// Error already wrapped by map_models.POIPayload.Validate; propagate it without wrapping again.
			return nil, nil, err
		}

		payloads = append(payloads, p)
		ids = append(ids, p.ID)
	}

	return payloads, ids, nil
}
