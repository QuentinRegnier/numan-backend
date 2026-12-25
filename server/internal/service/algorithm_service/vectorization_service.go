package algorithm_service

import (
	"context"
	"encoding/binary"
	"math"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

// ############################################################################
// # PILIER 3 : VECTORISATION DU CONTENU CÔTÉ SERVEUR
// ############################################################################

// contentVectorPayload est la structure sérialisée dans Redis sous content:vec:{post_id}.
type contentVectorPayload struct {
	Vector        []float32 `json:"v"`         // ĉ_p ∈ R^224 (normalisé L2)
	LSHHash       uint32    `json:"lsh"`       // Hash LSH pré-calculé pour le bucket
	AuthorID      int64     `json:"author_id"` // Pour le calcul de B(u,p)
	PriorityLevel int       `json:"priority"`  // Multiplicateur pour la Caissière
}

// ContentVectorOptions permet d'injecter les embeddings externes optionnels.
type ContentVectorOptions struct {
	TagEmbeddings  map[string][]float32
	AuthorSocEmbed []float32
}

// ############################################################################
// # ENTRÉE PUBLIQUE : GÉNÉRATION ET SAUVEGARDE
// ############################################################################

const (
	contentVectorBinMagic   = "CVB1"
	contentVectorBinHeader  = 20 // 4 (magic) + 8 (authorID) + 4 (priorityLevel) + 4 (lshHash)
	contentVectorBinPayload = contentVectorBinHeader + variables.VectorDimTotal*4
)

// encodeContentVectorBinary sérialise un contentVectorPayload sans réflexion ni MsgPack.
func encodeContentVectorBinary(p contentVectorPayload) []byte {
	buf := make([]byte, contentVectorBinPayload)
	copy(buf[0:4], contentVectorBinMagic)
	binary.LittleEndian.PutUint64(buf[4:12], uint64(p.AuthorID))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(int32(p.PriorityLevel)))
	binary.LittleEndian.PutUint32(buf[16:20], p.LSHHash)
	off := contentVectorBinHeader
	for _, f := range p.Vector {
		binary.LittleEndian.PutUint32(buf[off:off+4], math.Float32bits(f))
		off += 4
	}
	return buf
}

// decodeContentVectorBinary décode un payload binaire CVB1 directement dans vecDst (longueur VectorDimTotal).
func decodeContentVectorBinary(raw []byte, vecDst []float32) (authorID int64, priorityLevel int, lshHash uint32, ok bool) {
	if len(raw) != contentVectorBinPayload || string(raw[:4]) != contentVectorBinMagic || len(vecDst) < variables.VectorDimTotal {
		return 0, 0, 0, false
	}
	authorID = int64(binary.LittleEndian.Uint64(raw[4:12]))
	priorityLevel = int(int32(binary.LittleEndian.Uint32(raw[12:16])))
	lshHash = binary.LittleEndian.Uint32(raw[16:20])
	off := contentVectorBinHeader
	for i := 0; i < variables.VectorDimTotal; i++ {
		vecDst[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[off : off+4]))
		off += 4
	}
	return authorID, priorityLevel, lshHash, true
}

// decodeContentVectorInto décode un payload CVB1 (sans réflexion) ou MsgPack legacy dans vecDst.
func decodeContentVectorInto(raw []byte, vecDst []float32) (authorID int64, priorityLevel int, lshHash uint32, ok bool) {
	if authorID, priorityLevel, lshHash, ok = decodeContentVectorBinary(raw, vecDst); ok {
		return authorID, priorityLevel, lshHash, true
	}
	var payload contentVectorPayload
	if err := msgpack.Unmarshal(raw, &payload); err != nil || len(payload.Vector) != variables.VectorDimTotal {
		return 0, 0, 0, false
	}
	copy(vecDst, payload.Vector)
	return payload.AuthorID, payload.PriorityLevel, payload.LSHHash, true
}

// loadContentVectorPayload charge un contentVectorPayload (CVB1 ou MsgPack legacy) depuis L1.
func loadContentVectorPayload(ctx context.Context, postID int64) (contentVectorPayload, error) {
	raw, err := redis.ContentVectors.GetBytes(ctx, postID)
	if err != nil {
		return contentVectorPayload{}, err
	}
	vec := make([]float32, variables.VectorDimTotal)
	authorID, prio, lsh, ok := decodeContentVectorInto(raw, vec)
	if !ok {
		return contentVectorPayload{}, msgpack.Unmarshal(raw, &contentVectorPayload{})
	}
	return contentVectorPayload{
		Vector:        vec,
		LSHHash:       lsh,
		AuthorID:      authorID,
		PriorityLevel: prio,
	}, nil
}

// EncodeContentVectorBinaryRaw sérialise un vecteur 224D au format binaire compact CVB1 (utilisé en prod et dans les benchmarks).
func EncodeContentVectorBinaryRaw(authorID int64, priorityLevel int, lshHash uint32, vec []float32) []byte {
	return encodeContentVectorBinary(contentVectorPayload{
		Vector:        vec,
		LSHHash:       lshHash,
		AuthorID:      authorID,
		PriorityLevel: priorityLevel,
	})
}

// StoreContentVector calcule et stocke de manière asynchrone le vecteur ĉ_p du post.
func StoreContentVector(ctx context.Context, post post_models.PostPayload) {
	fullVector := ComputeContentVectorFull(ctx, post, nil)

	payload := contentVectorPayload{
		Vector:        fullVector,
		LSHHash:       defaultLSHEngine.computeHash(fullVector),
		AuthorID:      post.UserID,
		PriorityLevel: post.PriorityLevel,
	}

	if err := redis.ContentVectors.SetPrimitive(ctx, post.ID, encodeContentVectorBinary(payload)); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(post.ID).Msg("content_vector_cache_set_failed")
		return
	}

	if err := storeLSHBucket(ctx, post.ID, payload.LSHHash); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(post.ID).Msg("lsh_bucket_update_failed")
	}
}

// UpdatePostEngagementVector met à jour de manière asynchrone le bloc engagement.
func UpdatePostEngagementVector(ctx context.Context, post post_models.PostPayload) {
	// 1. TENTATIVE L1 : Récupération du vecteur actuel
	payload, err := loadContentVectorPayload(ctx, post.ID)
	if err != nil || len(payload.Vector) != variables.VectorDimTotal {
		numan_log.Debug(ctx).Err(err).Dep(numan_log.DepRedis).PostID(post.ID).Msg("content_vector_cache_miss_recomputing")
		// FALLBACK : Recalcul complet si le payload est absent (Auto-guérison par calcul)
		StoreContentVector(ctx, post)
		return
	}

	// 2. Mise à jour uniquement du bloc engagement [152:160)
	engagementStartIndex := variables.VectorOffEng
	engagementEndIndex := variables.VectorOffEng + variables.VectorDimEng
	engagementBlock := payload.Vector[engagementStartIndex:engagementEndIndex]

	computeEngagementBlock(post, engagementBlock)

	// 3. Re-normalisation L2 après modification du bloc
	normalizeL2(payload.Vector)

	// 4. Mise à jour du hash LSH après re-normalisation
	payload.LSHHash = defaultLSHEngine.computeHash(payload.Vector)

	// 5. Sauvegarde atomique L1
	if err := redis.ContentVectors.SetPrimitive(ctx, post.ID, encodeContentVectorBinary(payload)); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(post.ID).Msg("content_vector_engagement_update_failed")
	}
}

// ############################################################################
// # IMPLÉMENTATION INTERNE : CONSTRUCTION DES BLOCS
// ############################################################################

// ComputeContentVectorFull construit le vecteur complet ĉ_p ∈ R^224 normalisé.
func ComputeContentVectorFull(ctx context.Context, post post_models.PostPayload, options *ContentVectorOptions) []float32 {
	fullVector := make([]float32, variables.VectorDimTotal)

	categoricalBlock := fullVector[variables.VectorOffCat : variables.VectorOffCat+variables.VectorDimCat]
	temporalBlock := fullVector[variables.VectorOffTemp : variables.VectorOffTemp+variables.VectorDimTemp]
	engagementBlock := fullVector[variables.VectorOffEng : variables.VectorOffEng+variables.VectorDimEng]
	socialBlock := fullVector[variables.VectorOffSoc : variables.VectorOffSoc+variables.VectorDimSoc]

	// BLOC 1 : Catégoriel
	if options != nil && len(options.TagEmbeddings) > 0 {
		computeCategoricalBlock(ctx, post.Hashtags, options.TagEmbeddings, categoricalBlock)
	}

	// BLOC 2 : Temporel
	computeTemporalBlock(domain.MillisToTime(post.CreatedAt).Hour(), temporalBlock)

	// BLOC 3 : Engagement
	computeEngagementBlock(post, engagementBlock)

	// BLOC 4 : Social
	if options != nil && len(options.AuthorSocEmbed) >= variables.VectorDimSoc {
		computeSocialBlock(options.AuthorSocEmbed, socialBlock)
	}

	// Normalisation L2 finale pour garantir <ĉ_p, û> ≡ cos(c_p, u)
	normalizeL2(fullVector)

	return fullVector
}

// computeCategoricalBlock calcule le bloc catégoriel c_p^(cat) ∈ R^128.
func computeCategoricalBlock(ctx context.Context, hashtags []string, embeddings map[string][]float32, targetBlock []float32) {
	for _, tag := range hashtags {
		normalizedTag := service.NormalizeHashtag(ctx, tag)
		embeddingVector, exists := embeddings[normalizedTag]

		if !exists || len(embeddingVector) < variables.VectorDimCat {
			continue
		}

		for k := 0; k < variables.VectorDimCat; k++ {
			targetBlock[k] += embeddingVector[k]
		}
	}

	divisor := float32(len(hashtags) + 1)
	if divisor > 0 {
		inverseDivisor := float32(1.0) / divisor
		for k := range targetBlock {
			targetBlock[k] *= inverseDivisor
		}
	}
}

// computeTemporalBlock calcule le bloc temporel c_p^(temp) ∈ R^24.
func computeTemporalBlock(publicationHour int, targetBlock []float32) {
	varianceDenominator := 2.0 * variables.TDDSigmaHours * variables.TDDSigmaHours

	var sumProbabilities float64
	for hourIndex := 0; hourIndex < 24; hourIndex++ {
		difference := float64(hourIndex - publicationHour)
		gaussianValue := math.Exp(-(difference * difference) / varianceDenominator)
		targetBlock[hourIndex] = float32(gaussianValue)
		sumProbabilities += gaussianValue
	}

	if sumProbabilities > 1e-12 {
		inverseProbabilitySum := float32(1.0 / sumProbabilities)
		for hourIndex := 0; hourIndex < 24; hourIndex++ {
			targetBlock[hourIndex] *= inverseProbabilitySum
		}
	}
}

// computeEngagementBlock calcule le bloc engagement c_p^(eng) ∈ R^8.
func computeEngagementBlock(post post_models.PostPayload, targetBlock []float32) {
	applySigmoid := func(x float64) float32 {
		return float32(1.0 / (1.0 + math.Exp(-x)))
	}

	views := math.Max(1.0, float64(post.ViewCount))
	likes := math.Max(0.0, float64(post.LikeCount))
	comments := math.Max(0.0, float64(post.CommentCount))

	targetBlock[0] = 0.0                                                 // τ̄_dwell (zéro à la création)
	targetBlock[1] = 0.0                                                 // σ_τ (zéro à la création)
	targetBlock[2] = applySigmoid(likes / views * 10.0)                  // r_like
	targetBlock[3] = applySigmoid(comments / math.Max(1.0, likes) * 5.0) // r_comment
	targetBlock[4] = 0.0                                                 // r_scroll_deep
	targetBlock[5] = 0.0                                                 // r_profile_visit

	mediaCount := float64(len(post.MediaIDs))
	targetBlock[6] = float32(math.Min(1.0, mediaCount/5.0)) // n̄_session proxy

	if post.HasMedia {
		targetBlock[7] = 0.5 // d̄_session proxy
	} else {
		targetBlock[7] = 0.0
	}
}

// computeSocialBlock copie l'embedding social de l'auteur.
func computeSocialBlock(authorSocialEmbedding []float32, targetBlock []float32) {
	dimensionSize := variables.VectorDimSoc
	if len(authorSocialEmbedding) < dimensionSize {
		dimensionSize = len(authorSocialEmbedding)
	}
	copy(targetBlock[:dimensionSize], authorSocialEmbedding[:dimensionSize])
}

// normalizeL2 normalise le vecteur à la norme unitaire (in-place).
func normalizeL2(vectorToNormalize []float32) {
	var squaredNormSum float64
	for _, value := range vectorToNormalize {
		squaredNormSum += float64(value) * float64(value)
	}

	if squaredNormSum < 1e-12 {
		return // Vecteur quasi-nul
	}

	inverseNorm := float32(1.0 / math.Sqrt(squaredNormSum))
	for i := range vectorToNormalize {
		vectorToNormalize[i] *= inverseNorm
	}
}
