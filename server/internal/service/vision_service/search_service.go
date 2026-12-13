package vision_service

import (
	"context"
	"fmt"
	"math/bits"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const (
	visualSearchSessionTTL         = 1 * time.Hour
	adminThumbnailPresignTTL       = 15 * time.Minute
	maxRANSACCandidatesPerSearch   = 50
	maxPDQScanPagesPerSearch       = 50
	visualLineageLegalReminderNote = "Une correspondance visuelle indique une filiation probable/forte entre fichiers, mais ne prouve pas à elle seule l'identité du diffuseur ; rapprocher des journaux LCEN et des watermarks."
)

// PDQHammingDistance calcule la distance de Hamming (0..256) entre deux empreintes PDQ de 32 octets.
// Retourne -1 si l'une des empreintes n'a pas exactement 32 octets.
func PDQHammingDistance(a, b []byte) int {
	if len(a) != 32 || len(b) != 32 {
		return -1
	}
	dist := 0
	for i := 0; i < 32; i++ {
		dist += bits.OnesCount8(a[i] ^ b[i])
	}
	return dist
}

// ClassifyMatchConfidence classe un candidat dans l'un des 3 niveaux explicites
// (`strong_match`, `probable_match`, `review_required`) à partir des seuils configurables.
func ClassifyMatchConfidence(ev vision_models.VisualMatchEvidence) (string, []string) {
	pdqStrong := variables.VisionPDQStrongThreshold
	if pdqStrong <= 0 {
		pdqStrong = 31
	}
	pdqProbable := variables.VisionPDQProbableThreshold
	if pdqProbable <= 0 {
		pdqProbable = 63
	}
	ransacStrong := variables.VisionRANSACMinInliersStrong
	if ransacStrong <= 0 {
		ransacStrong = 25
	}
	ransacProbable := variables.VisionRANSACMinInliersProbable
	if ransacProbable <= 0 {
		ransacProbable = 12
	}

	matchTypes := make([]string, 0, 4)
	if ev.ExactSHA256Match {
		matchTypes = append(matchTypes, vision_models.MatchFilterExact)
	}
	if ev.PDQHammingDistance >= 0 && ev.PDQHammingDistance <= pdqProbable+17 {
		matchTypes = append(matchTypes, vision_models.MatchFilterPerceptual)
	}
	if ev.ORBMatchedPoints > 0 {
		matchTypes = append(matchTypes, vision_models.MatchFilterLocal)
	}
	if ev.HomographyValid && ev.RANSACInliers >= ransacProbable {
		matchTypes = append(matchTypes, vision_models.MatchFilterGeometricStrong)
	}

	if ev.ExactSHA256Match ||
		(ev.PDQHammingDistance >= 0 && ev.PDQHammingDistance <= pdqStrong) ||
		(ev.HomographyValid && ev.RANSACInliers >= ransacStrong) {
		return vision_models.ConfidenceStrongMatch, matchTypes
	}

	orbProbable := variables.VisionORBMinMatchedPointsProbable
	if orbProbable <= 0 {
		orbProbable = 30
	}
	if (ev.PDQHammingDistance >= 0 && ev.PDQHammingDistance <= pdqProbable) ||
		(ev.HomographyValid && ev.RANSACInliers >= ransacProbable) ||
		ev.ORBMatchedPoints >= orbProbable {
		return vision_models.ConfidenceProbableMatch, matchTypes
	}

	return vision_models.ConfidenceReviewRequired, matchTypes
}

// StartVisualSearchService crée une session de recherche visuelle administrateur à la demande,
// exécute le pipeline SHA-256 -> PDQ -> ORB -> (optionnel) RANSAC et journalise l'accès.
func StartVisualSearchService(ctx context.Context, adminUserID int64, input vision_models.StartVisualSearchInput) (vision_models.VisualSearchOutput, error) {
	if err := input.Validate(); err != nil {
		return vision_models.VisualSearchOutput{}, err
	}

	sess, errSrc := resolveVisualSearchSource(ctx, adminUserID, input)
	if errSrc != nil {
		return vision_models.VisualSearchOutput{}, errSrc
	}

	if errSave := postgres.FuncCreateVisualSearchSession(ctx, sess); errSave != nil {
		return vision_models.VisualSearchOutput{}, errSave
	}
	if errCache := repoRedis.SaveVisualSearchSession(ctx, sess, visualSearchSessionTTL); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64("search_id", sess.SearchID).Msg("visual_search_session_cache_save_failed")
	}

	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminUserID,
		"ADMIN_VISUAL_SEARCH",
		1,
		sess.SearchID,
		fmt.Sprintf("visual_search:blob=%d:media=%d", sess.SourceBlobID, sess.SourceMediaID),
	); errAudit != nil {
		return vision_models.VisualSearchOutput{}, errAudit
	}

	return executeVisualSearchPipeline(ctx, sess, input.Limit, input.Filters, input.RunRANSAC)
}

// ExpandVisualSearchService élargit une recherche existante (100 -> 500 -> 1000+) sans recalculer les empreintes source.
func ExpandVisualSearchService(ctx context.Context, adminUserID int64, searchID int64, input vision_models.ExpandVisualSearchInput) (vision_models.VisualSearchOutput, error) {
	if searchID <= 0 {
		return vision_models.VisualSearchOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "search_id invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return vision_models.VisualSearchOutput{}, err
	}

	sess, errLoad := loadVisualSearchSession(ctx, searchID)
	if errLoad != nil {
		return vision_models.VisualSearchOutput{}, errLoad
	}
	nowMs := domain.NowMillis()
	if sess.ExpiresAt > 0 && nowMs > sess.ExpiresAt {
		return vision_models.VisualSearchOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Cette session de recherche visuelle a expiré.", nil)
	}

	if input.Limit > sess.CurrentLimit {
		sess.CurrentLimit = input.Limit
		sess.UpdatedAt = nowMs
		if errUp := postgres.FuncUpdateVisualSearchSessionLimit(ctx, searchID, input.Limit, nowMs); errUp != nil {
			return vision_models.VisualSearchOutput{}, errUp
		}
		_ = repoRedis.SaveVisualSearchSession(ctx, sess, visualSearchSessionTTL)
	}

	numan_log.Info(ctx).
		Int64("admin_user_id", adminUserID).
		Int64("search_id", searchID).
		Int("limit", input.Limit).
		Bool("run_ransac", input.RunRANSAC).
		Msg("admin_visual_search_expanded")

	return executeVisualSearchPipeline(ctx, sess, input.Limit, input.Filters, input.RunRANSAC)
}

// BulkModerateVisualMatchesService applique une décision de modération groupée (quarantaine, rejet ou soft-delete)
// après validation humaine, évince le cache L1 et écrit une entrée obligatoire dans compliance.vault_access_audit.
// AUCUNE suppression physique S3 n'est exécutée ici.
func BulkModerateVisualMatchesService(ctx context.Context, adminUserID int64, searchID int64, input vision_models.BulkModerateVisualMatchesInput) (vision_models.BulkModerateVisualMatchesOutput, error) {
	if searchID <= 0 {
		return vision_models.BulkModerateVisualMatchesOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "search_id invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return vision_models.BulkModerateVisualMatchesOutput{}, err
	}

	sess, errLoad := loadVisualSearchSession(ctx, searchID)
	if errLoad != nil {
		return vision_models.BulkModerateVisualMatchesOutput{}, errLoad
	}

	var targetVis int16
	switch input.Action {
	case vision_models.BulkModerationActionQuarantine:
		targetVis = variables.MediaVisibilityQuarantine // 2
	case vision_models.BulkModerationActionReject:
		targetVis = variables.MediaVisibilityRejected // -2
	case vision_models.BulkModerationActionSoftDelete:
		targetVis = variables.MediaVisibilitySoftDeleted // -1
	default:
		return vision_models.BulkModerateVisualMatchesOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Action de modération non autorisée.", nil)
	}

	nowMs := domain.NowMillis()
	operationID := pkg.SafeGenerateID()

	auditRef := fmt.Sprintf("search_id=%d;op_id=%d;source_blob=%d;action=%s;count=%d;reason=%s",
		sess.SearchID, operationID, sess.SourceBlobID, input.Action, len(input.MediaIDs), input.Reason)
	if input.LegalBasisRef != "" {
		auditRef += ";ref=" + input.LegalBasisRef
	}
	if len(auditRef) > 500 {
		auditRef = auditRef[:500]
	}

	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminUserID,
		"ADMIN_VISUAL_SEARCH_BULK_MODERATE",
		1,
		operationID,
		auditRef,
	); errAudit != nil {
		return vision_models.BulkModerateVisualMatchesOutput{}, errAudit
	}

	updatedItems, errUpd := postgres.FuncBulkUpdateMediaVisibility(ctx, input.MediaIDs, targetVis, nowMs)
	if errUpd != nil {
		return vision_models.BulkModerateVisualMatchesOutput{}, errUpd
	}

	for _, it := range updatedItems {
		_ = object_cache_service.DeleteMediaFromObjectCache(ctx, it.MediaID)
	}

	numan_log.Info(ctx).
		Int64("admin_user_id", adminUserID).
		Int64("search_id", searchID).
		Int64("operation_id", operationID).
		Str("action", input.Action).
		Int("updated_count", len(updatedItems)).
		Msg("admin_visual_search_bulk_moderation_applied")

	return vision_models.BulkModerateVisualMatchesOutput{
		SearchID:    searchID,
		OperationID: operationID,
		Action:      input.Action,
		Updated:     len(updatedItems),
		Items:       updatedItems,
		AuditedAtMs: nowMs,
	}, nil
}

func loadVisualSearchSession(ctx context.Context, searchID int64) (vision_models.VisualSearchSession, error) {
	if cached, ok, _ := repoRedis.GetVisualSearchSession(ctx, searchID); ok {
		return cached, nil
	}
	sess, err := postgres.FuncGetVisualSearchSession(ctx, searchID)
	if err != nil {
		return vision_models.VisualSearchSession{}, err
	}
	_ = repoRedis.SaveVisualSearchSession(ctx, sess, visualSearchSessionTTL)
	return sess, nil
}

func resolveVisualSearchSource(ctx context.Context, adminUserID int64, input vision_models.StartVisualSearchInput) (vision_models.VisualSearchSession, error) {
	nowMs := domain.NowMillis()
	sess := vision_models.VisualSearchSession{
		SearchID:      pkg.SafeGenerateID(),
		AdminUserID:   adminUserID,
		SourceMediaID: input.MediaID,
		SourceBlobID:  input.BlobID,
		CurrentLimit:  input.Limit,
		Status:        1,
		CreatedAt:     nowMs,
		UpdatedAt:     nowMs,
		ExpiresAt:     nowMs + visualSearchSessionTTL.Milliseconds(),
	}

	if input.MediaID > 0 {
		m, err := postgres.FuncGetMedia(ctx, input.MediaID)
		if err != nil {
			return vision_models.VisualSearchSession{}, err
		}
		sess.SourceStoragePath = m.StoragePath
		if m.BlobID > 0 {
			sess.SourceBlobID = m.BlobID
		}
	}

	if sess.SourceBlobID > 0 {
		blob, err := postgres.FuncGetMediaBlobByID(ctx, sess.SourceBlobID)
		if err != nil {
			return vision_models.VisualSearchSession{}, err
		}
		sess.SourceSHA256 = blob.SHA256
		sess.SourceStoragePath = blob.StoragePath
		if idx, errIdx := postgres.FuncGetMediaVisualIndexByBlob(ctx, sess.SourceBlobID); errIdx == nil {
			sess.SourcePDQHash = idx.PDQHash
			sess.SourceORBFeaturePath = idx.ORBFeaturePath
		}
	} else if input.StoragePath != "" {
		sess.SourceStoragePath = input.StoragePath
	}

	if sess.SourceStoragePath == "" {
		return vision_models.VisualSearchSession{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Impossible de résoudre le chemin S3 de l'image source.", nil)
	}
	if sess.SourceSHA256 == "" {
		// Fallback déterministe si un média historique n'a pas encore été backfillé.
		sess.SourceSHA256 = strings.Repeat("0", 64)
	}

	// Calcul à la volée de PDQ si manquant et worker disponible.
	if len(sess.SourcePDQHash) != 32 {
		if pdqExt := ResolvePDQExtractor(); pdqExt != nil {
			if res, errPDQ := pdqExt.ExtractPDQ(ctx, vision_models.PendingPDQBlobItem{
				BlobID:      sess.SourceBlobID,
				SHA256:      sess.SourceSHA256,
				StoragePath: sess.SourceStoragePath,
				Format:      "avif",
			}); errPDQ == nil && len(res.PDQHash) == 32 {
				sess.SourcePDQHash = res.PDQHash
			}
		}
	}

	return sess, nil
}

type blobCandidate struct {
	blobID         int64
	orbFeaturePath string
	evidence       vision_models.VisualMatchEvidence
}

func executeVisualSearchPipeline(
	ctx context.Context,
	sess vision_models.VisualSearchSession,
	limit int,
	filters []string,
	runRANSAC bool,
) (vision_models.VisualSearchOutput, error) {
	candidates := make(map[int64]*blobCandidate)
	getOrCreate := func(blobID int64) *blobCandidate {
		c, ok := candidates[blobID]
		if !ok {
			c = &blobCandidate{
				blobID:   blobID,
				evidence: vision_models.VisualMatchEvidence{PDQHammingDistance: -1},
			}
			candidates[blobID] = c
		}
		return c
	}

	// Niveau 1 : SHA-256 exact
	if sess.SourceBlobID > 0 {
		c := getOrCreate(sess.SourceBlobID)
		c.orbFeaturePath = sess.SourceORBFeaturePath
		c.evidence.ExactSHA256Match = true
		if len(sess.SourcePDQHash) == 32 {
			c.evidence.PDQHammingDistance = 0
		}
	} else if sess.SourceSHA256 != "" && sess.SourceSHA256 != strings.Repeat("0", 64) {
		if exactBlob, errExact := postgres.FuncGetMediaBlobBySHA256(ctx, sess.SourceSHA256); errExact == nil {
			c := getOrCreate(exactBlob.ID)
			c.evidence.ExactSHA256Match = true
		}
	}

	// Niveau 2 : PDQ Hamming scan sur content.media_visual_index
	if len(sess.SourcePDQHash) == 32 {
		pdqCutoff := variables.VisionPDQProbableThreshold
		if pdqCutoff <= 0 {
			pdqCutoff = 63
		}
		pdqCutoff += 17 // Inclut une bande review_required pour l'examen humain
		var afterID int64
		for page := 0; page < maxPDQScanPagesPerSearch; page++ {
			rows, errPDQ := postgres.FuncListVisualIndexPDQCandidates(ctx, afterID, 1000)
			if errPDQ != nil {
				numan_log.Warn(ctx).Err(errPDQ).Dep(numan_log.DepPostgres).Int64("search_id", sess.SearchID).Msg("visual_search_pdq_scan_failed")
				break
			}
			if len(rows) == 0 {
				break
			}
			for _, r := range rows {
				afterID = r.BlobID
				d := PDQHammingDistance(sess.SourcePDQHash, r.PDQHash)
				if d >= 0 && d <= pdqCutoff {
					c := getOrCreate(r.BlobID)
					c.evidence.PDQHammingDistance = d
					if r.SHA256 == sess.SourceSHA256 {
						c.evidence.ExactSHA256Match = true
					}
					if c.orbFeaturePath == "" && r.ORBFeaturePath != "" {
						c.orbFeaturePath = r.ORBFeaturePath
					}
				}
			}
			if len(rows) < 1000 {
				break
			}
		}
	}

	// Niveau 3 : Recherche ORB sur l'index binaire NVMe du worker C++
	searchCli := ResolveVisualSearchClient()
	if searchCli != nil {
		hits, errORB := searchCli.SearchORBCandidates(ctx, sess.SourceBlobID, sess.SourceSHA256, sess.SourceStoragePath, sess.SourceORBFeaturePath, limit, 64)
		if errORB != nil {
			numan_log.Warn(ctx).Err(errORB).Int64("search_id", sess.SearchID).Msg("visual_search_orb_candidates_failed")
		} else {
			for _, h := range hits {
				c := getOrCreate(h.BlobID)
				if h.MatchedDescriptors > c.evidence.ORBMatchedPoints {
					c.evidence.ORBMatchedPoints = h.MatchedDescriptors
				}
			}
		}
	}

	// Niveau 4 : Vérification géométrique RANSAC sur les top candidats uniquement (coût CPU maîtrisé)
	if runRANSAC && searchCli != nil && sess.SourceORBFeaturePath != "" && len(candidates) > 0 {
		maxRANSAC := variables.VisionRANSACMaxCandidates
		if maxRANSAC <= 0 {
			maxRANSAC = maxRANSACCandidatesPerSearch
		}
		ransacRefs := selectTopRANSACCandidates(ctx, candidates, sess.SourceBlobID, maxRANSAC)
		if len(ransacRefs) > 0 {
			lowe := variables.VisionORBLoweRatio
			if lowe <= 0 {
				lowe = 0.75
			}
			reproj := variables.VisionRANSACReprojThreshold
			if reproj <= 0 {
				reproj = 5.0
			}
			vResults, errRansac := searchCli.VerifyRANSAC(ctx, sess.SourceORBFeaturePath, ransacRefs, lowe, reproj)
			if errRansac != nil {
				numan_log.Warn(ctx).Err(errRansac).Int64("search_id", sess.SearchID).Msg("visual_search_ransac_failed")
			} else {
				for _, vr := range vResults {
					if c, ok := candidates[vr.BlobID]; ok {
						c.evidence.RANSACInliers = vr.Inliers
						c.evidence.RANSACInlierRatio = vr.InlierRatio
						c.evidence.HomographyScore = vr.HomographyScore
						c.evidence.HomographyValid = vr.HomographyValid
					}
				}
			}
		}
	}

	// Résolution de toutes les occurrences content.media associées aux blob_ids (inclut -1, -2, 2)
	blobIDs := make([]int64, 0, len(candidates))
	for id := range candidates {
		blobIDs = append(blobIDs, id)
	}
	occurrences, errOcc := postgres.FuncFindMediaOccurrencesByBlobIDs(ctx, blobIDs)
	if errOcc != nil {
		return vision_models.VisualSearchOutput{}, errOcc
	}

	filterSet := make(map[string]struct{}, len(filters))
	for _, f := range filters {
		filterSet[f] = struct{}{}
	}

	bucket := resolvePrivateBucket()
	results := make([]vision_models.VisualSearchMatchItem, 0, len(occurrences))
	for _, occ := range occurrences {
		cand, ok := candidates[occ.BlobID]
		if !ok {
			continue
		}
		tier, matchTypes := ClassifyMatchConfidence(cand.evidence)
		if len(filterSet) > 0 && !matchesRequestedFilters(filterSet, tier, matchTypes) {
			continue
		}
		results = append(results, vision_models.VisualSearchMatchItem{
			ThumbnailURL:    presignAdminThumbnailBestEffort(ctx, bucket, occ.StoragePath),
			MediaID:         occ.MediaID,
			BlobID:          occ.BlobID,
			OwnerID:         occ.OwnerID,
			PostIDs:         occ.PostIDs,
			ConversationIDs: occ.ConversationIDs,
			CreatedAt:       occ.CreatedAt,
			Visibility:      occ.Visibility,
			ConfidenceTier:  tier,
			LineageScore:    ComputeLineageScore(cand.evidence),
			MatchTypes:      matchTypes,
			Evidence:        cand.evidence,
		})
	}

	// Tri déterministe : strong_match > probable_match > review_required, puis score de filiation décroissant
	sort.Slice(results, func(i, j int) bool {
		ri, rj := tierRank(results[i].ConfidenceTier), tierRank(results[j].ConfidenceTier)
		if ri != rj {
			return ri < rj
		}
		if results[i].LineageScore != results[j].LineageScore {
			return results[i].LineageScore > results[j].LineageScore
		}
		if results[i].Evidence.RANSACInliers != results[j].Evidence.RANSACInliers {
			return results[i].Evidence.RANSACInliers > results[j].Evidence.RANSACInliers
		}
		return results[i].CreatedAt > results[j].CreatedAt
	})

	if len(results) > limit {
		results = results[:limit]
	}

	out := vision_models.VisualSearchOutput{
		SearchID:          sess.SearchID,
		SourceMediaID:     sess.SourceMediaID,
		SourceBlobID:      sess.SourceBlobID,
		SourceSHA256:      sess.SourceSHA256,
		Limit:             limit,
		TotalMatches:      len(results),
		Results:           results,
		VisualLineageNote: visualLineageLegalReminderNote,
	}
	for _, r := range results {
		switch r.ConfidenceTier {
		case vision_models.ConfidenceStrongMatch:
			out.StrongCount++
		case vision_models.ConfidenceProbableMatch:
			out.ProbableCount++
		default:
			out.ReviewCount++
		}
	}
	return out, nil
}

func selectTopRANSACCandidates(ctx context.Context, candidates map[int64]*blobCandidate, sourceBlobID int64, maxN int) []RANSACCandidateRef {
	ordered := make([]*blobCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.blobID == sourceBlobID || c.evidence.ExactSHA256Match {
			continue
		}
		ordered = append(ordered, c)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].evidence.ORBMatchedPoints != ordered[j].evidence.ORBMatchedPoints {
			return ordered[i].evidence.ORBMatchedPoints > ordered[j].evidence.ORBMatchedPoints
		}
		return ordered[i].evidence.PDQHammingDistance < ordered[j].evidence.PDQHammingDistance
	})
	refs := make([]RANSACCandidateRef, 0, min(len(ordered), maxN))
	for _, c := range ordered {
		if len(refs) >= maxN {
			break
		}
		path := c.orbFeaturePath
		if path == "" {
			if idx, err := postgres.FuncGetMediaVisualIndexByBlob(ctx, c.blobID); err == nil {
				path = idx.ORBFeaturePath
				c.orbFeaturePath = path
			}
		}
		if path != "" {
			refs = append(refs, RANSACCandidateRef{BlobID: c.blobID, ORBFeaturePath: path})
		}
	}
	return refs
}

func matchesRequestedFilters(filterSet map[string]struct{}, tier string, matchTypes []string) bool {
	if _, ok := filterSet[vision_models.MatchFilterReviewRequired]; ok && tier == vision_models.ConfidenceReviewRequired {
		return true
	}
	for _, mt := range matchTypes {
		if _, ok := filterSet[mt]; ok {
			return true
		}
	}
	return false
}

func tierRank(tier string) int {
	switch tier {
	case vision_models.ConfidenceStrongMatch:
		return 0
	case vision_models.ConfidenceProbableMatch:
		return 1
	default:
		return 2
	}
}

func presignAdminThumbnailBestEffort(ctx context.Context, bucket, storagePath string) string {
	clean := strings.TrimPrefix(strings.TrimSpace(storagePath), "/")
	if clean == "" || minio.MinioClient == nil {
		return ""
	}
	u, err := minio.MinioClient.PresignedGetObject(ctx, bucket, clean, adminThumbnailPresignTTL, url.Values{})
	if err != nil || u == nil {
		return ""
	}
	return u.String()
}
