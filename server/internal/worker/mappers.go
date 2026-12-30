package worker

import (
	"fmt"
	json "github.com/goccy/go-json"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/report_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/lib/pq"
)

// ============================================================================
// CONTRAT D'INTERFACE : ENTITY MAPPER
// ============================================================================

// entityMapper définit le contrat obligatoire pour transformer un événement
// générique (Payload Go) en une ligne compatible avec le moteur COPY IN de PostgreSQL (L3).
type entityMapper interface {
	TableName() string                        // Nom complet de la table SQL (ex: "auth.users")
	Columns() []string                        // Liste ordonnée des colonnes ciblées
	ToRow(data any) ([]any, error)            // Transforme le struct Go en tableau de valeurs SQL
	BuildUpdateQuery(tempTable string) string // Génère la requête de fusion (MERGE/UPDATE)
}

// getMapper agit comme une usine (Factory Pattern).
// Il retourne le mapper spécifique correspondant au type d'entité asynchrone traité par Redis.
func getMapper(entity redis.EntityType) entityMapper {
	switch entity {
	case redis.EntityUser:
		return &userMapper{}
	case redis.EntitySession:
		return &sessionMapper{}
	case redis.EntityUserSettings:
		return &userSettingsMapper{}
	case redis.EntityRelation:
		return &relationMapper{}
	case redis.EntityPost:
		return &postMapper{}
	case redis.EntityComment:
		return &commentMapper{}
	case redis.EntityMediaBlob:
		return &mediaBlobMapper{}
	case redis.EntityMedia:
		return &mediaMapper{}
	case redis.EntityLike:
		return &likeMapper{}
	case redis.EntitySaved:
		return &savedMapper{}
	case redis.EntityRepost:
		return &repostMapper{}
	case redis.EntityMessage:
		return &messageMapper{}
	case redis.EntityMessageReaction:
		return &messageReactionMapper{}
	case redis.EntityConversation:
		return &conversationMapper{}
	case redis.EntityMembers:
		return &memberMapper{}
	case redis.EntityReport:
		return &reportMapper{}
	case redis.EntityView, redis.EntityTelemetry, redis.EntityPOICounter:
		// WB-9: Ces entités sont traitées exclusivement au niveau de la dénormalisation des métriques
		// (updateCountersPostgres) et ne représentent pas de lignes relationnelles indépendantes.
		return nil
	case redis.EntityPasskey:
		return &passkeyMapper{}
	case redis.EntityPOI:
		return &poiMapper{}
	case redis.EntityPOIReview:
		return &poiReviewMapper{}
	case redis.EntityArticle:
		return &articleMapper{}
	case redis.EntityInteractionEvent:
		return &interactionEventMapper{}
	case redis.EntityLCENLog:
		return &lcenLogMapper{}
	case redis.EntityWatermarkDelivery:
		return &watermarkDeliveryMapper{}
	default:
		return nil
	}
}

// ############################################################################
// # SCHÉMA : AUTH (Utilisateurs, Sessions, Relations, Paramètres)
// ############################################################################

// ============================================================================
// MAPPER : UTILISATEURS (auth.users)
// ============================================================================

type userMapper struct{}

func (m *userMapper) TableName() string { return "auth.users" }

func (m *userMapper) Columns() []string {
	return []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "trust_score", "last_infraction_at",
		"created_at", "updated_at", "two_factor_enabled", "two_factor_method", "totp_secret",
	}
}

func (m *userMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ──
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserMapper : Échec de la sérialisation du payload générique", err)
	}
	var u auth_models.UserPayload
	if err := json.Unmarshal(jsonBytes, &u); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserMapper : Échec de la désérialisation vers le modèle métier", err)
	}

	// ── ÉTAPE 2 : TRANSLATION DES VALEURS NULLES (SQL NULL) ──
	var phoneDB any = u.Phone
	if u.Phone == "" {
		phoneDB = nil
	}
	var birthdateDB any = u.Birthdate
	if u.Birthdate == 0 {
		birthdateDB = nil
	}
	var bioDB any = u.Bio
	if u.Bio == "" {
		bioDB = nil
	}
	var ppDB any = u.ProfilePictureID
	if u.ProfilePictureID == 0 {
		ppDB = nil
	}
	var locDB any = u.Location
	if u.Location == "" {
		locDB = nil
	}
	var schoolDB any = u.School
	if u.School == "" {
		schoolDB = nil
	}
	var workDB any = u.Work
	if u.Work == "" {
		workDB = nil
	}
	var banReasonDB any = u.BanReason
	if u.BanReason == "" {
		banReasonDB = nil
	}
	var banExpiresDB any = u.BanExpiresAt
	if u.BanExpiresAt == 0 {
		banExpiresDB = nil
	}
	var totpSecretDB any = u.TOTPSecret
	if u.TOTPSecret == "" {
		totpSecretDB = nil
	}
	var lastInfractionDB any = u.LastInfractionAt
	if u.LastInfractionAt == 0 {
		lastInfractionDB = nil
	}
	trustScore := u.TrustScore
	if trustScore < 0.0 {
		trustScore = 0.0
	} else if trustScore > 1.0 {
		trustScore = 1.0
	}

	badgesJSON, err := json.Marshal(u.Badges)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserMapper : Échec de la sérialisation des badges", err)
	}
	var badgesDB any = string(badgesJSON)
	if len(u.Badges) == 0 {
		badgesDB = "{}"
	}

	// ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL
	return []any{
		u.ID, u.Username, u.Email, u.EmailVerified, phoneDB, u.PhoneVerified,
		u.PasswordHash, u.FirstName, u.LastName, birthdateDB, u.Sex, bioDB,
		ppDB, u.Grade, locDB, schoolDB, workDB, badgesDB,
		u.Desactivated, u.Banned, banReasonDB, banExpiresDB, trustScore, lastInfractionDB,
		u.CreatedAt, u.UpdatedAt, u.TwoFactorEnabled, u.TwoFactorMethod, totpSecretDB,
	}, nil
}

func (m *userMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : PARAMÈTRES UTILISATEUR (auth.user_settings)
// ============================================================================
type userSettingsMapper struct{}

func (m *userSettingsMapper) TableName() string { return "auth.user_settings" }

func (m *userSettingsMapper) Columns() []string {
	return []string{
		"id", "user_id", "privacy", "notifications", "display_and_content",
		"telemetry_vector", "telemetry_tags", "telemetry_timestamp", "telemetry_lang_weights",
		"created_at", "updated_at",
	}
}

func (m *userSettingsMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserSettingsMapper : Échec de la sérialisation", err)
	}

	var s user_settings_models.UserSettingsPayload
	if err := json.Unmarshal(jsonBytes, &s); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserSettingsMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : SÉRIALISATION DES COLONNES JSONB ──────────────────────────
	privacyJSON, err := json.Marshal(s.Privacy)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserSettingsMapper : Échec de la sérialisation de privacy", err)
	}
	notifJSON, err := json.Marshal(s.Notifications)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserSettingsMapper : Échec de la sérialisation de notifications", err)
	}
	displayJSON, err := json.Marshal(s.DisplayAndContent)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserSettingsMapper : Échec de la sérialisation de display_and_content", err)
	}

	// ── ÉTAPE 3 : TRANSLATION DES VALEURS NULLES (SQL NULL) ─────────────────
	var telVecDB any = pq.Array(s.TelemetryVector)
	if len(s.TelemetryVector) == 0 {
		telVecDB = nil
	}

	var telTagsDB any = pq.Array(s.TelemetryTags)
	if len(s.TelemetryTags) == 0 {
		telTagsDB = nil
	}

	var telTsDB any = s.TelemetryTimestamp
	if s.TelemetryTimestamp == 0 {
		telTsDB = nil
	}

	langWeightsToSave := s.TelemetryLangWeights
	if len(langWeightsToSave) == 0 {
		langWeightsToSave = user_settings_models.DefaultLangWeights(s.DisplayAndContent.Language)
	}
	langWeightsJSON, err := json.Marshal(langWeightsToSave)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "UserSettingsMapper : Échec de la sérialisation de telemetry_lang_weights", err)
	}

	// ── ÉTAPE 4 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{
		s.ID, s.UserID, string(privacyJSON), string(notifJSON), string(displayJSON),
		telVecDB, telTagsDB, telTsDB, string(langWeightsJSON), s.CreatedAt, s.UpdatedAt,
	}, nil
}

func (m *userSettingsMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : SESSIONS D'APPAREILS (auth.sessions)
// ============================================================================
type sessionMapper struct{}

func (m *sessionMapper) TableName() string { return "auth.sessions" }

func (m *sessionMapper) Columns() []string {
	return []string{
		"id", "user_id", "master_token", "firebase_installation_id", "device_info",
		"ip_history", "current_secret", "last_secret", "last_jwt",
		"tolerance_time", "created_at", "expires_at",
	}
}

func (m *sessionMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SessionMapper : Échec de la sérialisation", err)
	}

	var s auth_models.SessionsPayload
	if err := json.Unmarshal(jsonBytes, &s); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SessionMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : SÉRIALISATION DES COLONNES JSONB ET NULLS ─────────────────
	deviceInfoJSON, err := json.Marshal(s.DeviceInfo)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SessionMapper : Échec de la sérialisation de device_info", err)
	}

	var devInfoDB any = string(deviceInfoJSON)
	if len(s.DeviceInfo) == 0 {
		devInfoDB = nil
	}

	var curSecDB any = s.CurrentSecret
	if s.CurrentSecret == "" {
		curSecDB = nil
	}

	var lastSecDB any = s.LastSecret
	if s.LastSecret == "" {
		lastSecDB = nil
	}

	var lastJwtDB any = s.LastJWT
	if s.LastJWT == "" {
		lastJwtDB = nil
	}

	var tolTimeDB any = s.ToleranceTime
	if s.ToleranceTime == 0 {
		tolTimeDB = nil
	}

	// ── ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{
		s.ID, s.UserID, s.MasterToken, s.FirebaseInstallationID, devInfoDB,
		pq.Array(s.IPHistory), curSecDB, lastSecDB, lastJwtDB,
		tolTimeDB, s.CreatedAt, s.ExpiresAt,
	}, nil
}

func (m *sessionMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : PASSKEY UTILISATEUR (auth.user_passkeys)
// ============================================================================
type passkeyMapper struct{}

func (m *passkeyMapper) TableName() string { return "auth.user_passkeys" }
func (m *passkeyMapper) Columns() []string {
	return []string{
		"id", "user_id", "credential_id", "public_key", "attestation_type",
		"aaguid", "sign_count", "device_name", "transports", "created_at", "updated_at",
	}
}

func (m *passkeyMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "PasskeyMapper : Échec de la sérialisation", err)
	}
	var p two_factor_models.PasskeyPayload
	if err := json.Unmarshal(jsonBytes, &p); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "PasskeyMapper : Échec de la désérialisation", err)
	}
	var aaguidDB any = p.AAGUID
	if len(p.AAGUID) == 0 {
		aaguidDB = nil
	}
	return []any{
		p.ID, p.UserID, p.CredentialID, p.PublicKey, p.AttestationType,
		aaguidDB, p.SignCount, p.DeviceName, pq.Array(p.Transports), p.CreatedAt, p.UpdatedAt,
	}, nil
}

func (m *passkeyMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : RELATIONS SOCIALES (auth.relations)
// ============================================================================
type relationMapper struct{}

func (m *relationMapper) TableName() string { return "auth.relations" }

func (m *relationMapper) Columns() []string {
	return []string{"id", "primary_id", "secondary_id", "state", "created_at", "updated_at"}
}

func (m *relationMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "RelationMapper : Échec de la sérialisation", err)
	}

	var r relation_models.RelationPayload
	if err := json.Unmarshal(jsonBytes, &r); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "RelationMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{r.ID, r.PrimaryID, r.SecondaryID, r.State, r.CreatedAt, r.UpdatedAt}, nil
}

func (m *relationMapper) BuildUpdateQuery(tempTable string) string {
	// Spécificité : L'Update se fait sur la clé composite (primary_id, secondary_id)
	return fmt.Sprintf(
		"UPDATE %s SET state = %s.state, updated_at = %s.updated_at FROM %s WHERE %s.primary_id = %s.primary_id AND %s.secondary_id = %s.secondary_id",
		m.TableName(), tempTable, tempTable, tempTable, m.TableName(), tempTable, m.TableName(), tempTable,
	)
}

// ############################################################################
// # SCHÉMA : CONTENT (Posts, Commentaires, Médias, Likes, Favoris)
// ############################################################################

// ============================================================================
// MAPPER : PUBLICATIONS (content.posts)
// ============================================================================
type postMapper struct{}

func (m *postMapper) TableName() string { return "content.posts" }

func (m *postMapper) Columns() []string {
	return []string{
		"id", "user_id", "content", "hashtags", "indirect_hashtags", "identifiers", "media_ids",
		"visibility", "priority_level", "location", "like_count",
		"comment_count", "view_count", "repost_count", "report_count", "has_media",
		"vector", "vector_version", "lang", "telemetry_dwell_sum", "telemetry_dwell_sq",
		"telemetry_clicks", "created_at", "updated_at",
	}
}

func (m *postMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "PostMapper : Échec de la sérialisation", err)
	}

	var p post_models.PostPayload
	if err := json.Unmarshal(jsonBytes, &p); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "PostMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : TRANSLATION DES VALEURS NULLES (SQL NULL) ─────────────────
	var contentDB any = p.Content
	if p.Content == "" {
		contentDB = nil
	}

	var locationDB any = p.Location
	if p.Location == "" {
		locationDB = nil
	}

	var vectorDB any = pq.Array(p.Vector)
	if len(p.Vector) == 0 {
		vectorDB = nil
	}

	// ── ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{
		p.ID, p.UserID, contentDB, pq.Array(p.Hashtags), pq.Array(p.IndirectHashtags), pq.Array(p.Identifiers), pq.Array(p.MediaIDs),
		p.Visibility, p.PriorityLevel, locationDB, p.LikeCount, p.CommentCount,
		p.ViewCount, p.RepostCount, p.ReportCount, p.HasMedia, vectorDB, p.VectorVersion, p.Lang, p.TelemetryDwellSum,
		p.TelemetryDwellSq, p.TelemetryClicks, p.CreatedAt, p.UpdatedAt,
	}, nil
}

func (m *postMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// ============================================================================
// MAPPER : BLOBS PHYSIQUES MÉDIA (content.media_blobs)
// ============================================================================
type mediaBlobMapper struct{}

func (m *mediaBlobMapper) TableName() string { return "content.media_blobs" }

func (m *mediaBlobMapper) Columns() []string {
	return []string{
		"id", "sha256", "storage_path", "size_bytes", "format",
		"width", "height", "storage_status", "ref_count", "grace_until",
		"created_at", "updated_at",
	}
}

func (m *mediaBlobMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MediaBlobMapper : Échec de la sérialisation", err)
	}
	var b media_models.MediaBlobPayload
	if err := json.Unmarshal(jsonBytes, &b); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MediaBlobMapper : Échec de la désérialisation", err)
	}
	var graceDB any
	if b.GraceUntil > 0 {
		graceDB = b.GraceUntil
	}
	return []any{
		b.ID, strings.ToLower(strings.TrimSpace(b.SHA256)), b.StoragePath, b.SizeBytes, b.Format,
		b.Width, b.Height, b.StorageStatus, b.RefCount, graceDB, b.CreatedAt, b.UpdatedAt,
	}, nil
}

func (m *mediaBlobMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : MÉDIAS (content.media)
// ============================================================================
type mediaMapper struct{}

func (m *mediaMapper) TableName() string { return "content.media" }

func (m *mediaMapper) Columns() []string {
	return []string{"id", "owner_id", "blob_id", "storage_path", "visibility", "ia_score", "created_at", "updated_at"}
}

func (m *mediaMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MediaMapper : Échec de la sérialisation", err)
	}

	var med media_models.MediaPayload
	if err := json.Unmarshal(jsonBytes, &med); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MediaMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : TRANSLATION DES VALEURS NULLES ────────────────────────────
	var blobDB any
	if med.BlobID > 0 {
		blobDB = med.BlobID
	}
	var storageDB any = med.StoragePath
	if med.StoragePath == "" {
		storageDB = nil
	}

	// ── ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{
		med.ID, med.OwnerID, blobDB, storageDB, med.Visibility, med.IAScore, med.CreatedAt, med.UpdatedAt,
	}, nil
}

func (m *mediaMapper) BuildUpdateQuery(tempTable string) string {
	// Préserve owner_id, blob_id et storage_path existants lors d'un update partiel (ex. rejet de modération).
	return fmt.Sprintf(`
		UPDATE content.media AS t
		SET owner_id     = CASE WHEN tmp.owner_id > 0 THEN tmp.owner_id ELSE t.owner_id END,
		    blob_id      = COALESCE(tmp.blob_id, t.blob_id),
		    storage_path = COALESCE(tmp.storage_path, t.storage_path),
		    visibility   = tmp.visibility,
		    ia_score     = tmp.ia_score,
		    updated_at   = GREATEST(t.updated_at, tmp.updated_at)
		FROM %s AS tmp
		WHERE t.id = tmp.id
	`, tempTable)
}

// ============================================================================
// MAPPER : COMMENTAIRES (content.comments)
// ============================================================================
type commentMapper struct{}

func (m *commentMapper) TableName() string { return "content.comments" }

func (m *commentMapper) Columns() []string {
	return []string{"id", "post_id", "user_id", "content", "visibility", "like_count", "score", "via_repost_id", "created_at", "updated_at"}
}

func (m *commentMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "CommentMapper : Échec de la sérialisation", err)
	}

	var c comment_models.CommentPayload
	if err := json.Unmarshal(jsonBytes, &c); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "CommentMapper : Échec de la désérialisation", err)
	}

	var viaRepostDB any
	if c.ViaRepostID != nil && *c.ViaRepostID > 0 {
		viaRepostDB = *c.ViaRepostID
	}

	// ── ÉTAPE 2 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{c.ID, c.PostID, c.UserID, c.Content, c.Visibility, c.LikeCount, c.Score, viaRepostDB, c.CreatedAt, c.UpdatedAt}, nil
}

func (m *commentMapper) BuildUpdateQuery(t string) string {
	return buildGenericUpdateQuery(m.TableName(), t, m.Columns())
}

// ============================================================================
// MAPPER : LIKES (content.likes)
// ============================================================================
type likeMapper struct{}

// likeWorkerPayload définit la structure allégée attendue par le Worker pour l'entité Like.
type likeWorkerPayload struct {
	ID          int64  `json:"id"`
	TargetType  int    `json:"target_type"`
	TargetID    int64  `json:"target_id"`
	UserID      int64  `json:"user_id"`
	ViaRepostID *int64 `json:"via_repost_id,omitempty"`
	CreatedAt   string `json:"created_at"`
}

func (m *likeMapper) TableName() string { return "content.likes" }

func (m *likeMapper) Columns() []string {
	return []string{"id", "target_type", "target_id", "user_id", "via_repost_id", "created_at"}
}

func (m *likeMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "LikeMapper : Échec de la sérialisation", err)
	}

	var l likeWorkerPayload
	if err := json.Unmarshal(jsonBytes, &l); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "LikeMapper : Échec de la désérialisation", err)
	}

	var viaRepostDB any
	if l.ViaRepostID != nil && *l.ViaRepostID > 0 {
		viaRepostDB = *l.ViaRepostID
	}

	// ── ÉTAPE 2 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{l.ID, l.TargetType, l.TargetID, l.UserID, viaRepostDB, l.CreatedAt}, nil
}

func (m *likeMapper) BuildUpdateQuery(_ string) string {
	return "" // Pas de mise à jour pour un Like (Insert ou Delete uniquement)
}

// ============================================================================
// MAPPER : FAVORIS (content.saved)
// ============================================================================
type savedMapper struct{}

func (m *savedMapper) TableName() string { return "content.saved" }

func (m *savedMapper) Columns() []string {
	return []string{"id", "user_id", "post_id", "created_at"}
}

func (m *savedMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SavedMapper : Échec de la sérialisation", err)
	}

	var s saved_models.SavedPayload
	if err := json.Unmarshal(jsonBytes, &s); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SavedMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{s.ID, s.UserID, s.PostID, s.CreatedAt}, nil
}

func (m *savedMapper) BuildUpdateQuery(_ string) string {
	return "" // Pas de mise à jour pour un Favori (Insert ou Delete uniquement)
}

// ============================================================================
// MAPPER : REPUBLICATIONS (content.reposts)
// ============================================================================
type repostMapper struct{}

func (m *repostMapper) TableName() string { return "content.reposts" }

func (m *repostMapper) Columns() []string {
	return []string{"id", "user_id", "original_post_id", "created_at", "deleted_at"}
}

func (m *repostMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "RepostMapper : Échec de la sérialisation", err)
	}

	var r repost_models.RepostPayload
	if err := json.Unmarshal(jsonBytes, &r); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "RepostMapper : Échec de la désérialisation", err)
	}

	var deletedAtDB any
	if r.DeletedAt != nil {
		deletedAtDB = *r.DeletedAt
	}

	return []any{r.ID, r.UserID, r.OriginalPostID, r.CreatedAt, deletedAtDB}, nil
}

func (m *repostMapper) BuildUpdateQuery(_ string) string {
	return "" // Pas d'update direct : création via COPY IN, annulation via func_soft_delete_repost
}

// ############################################################################
// # SCHÉMA : MESSAGING (Conversations, Membres, Messages)
// ############################################################################

// ============================================================================
// MAPPER : MESSAGES (messaging.messages)
// ============================================================================
type messageMapper struct{}

func (m *messageMapper) TableName() string { return "messaging.messages" }

func (m *messageMapper) Columns() []string {
	return []string{"id", "conversation_id", "sender_id", "message_type", "visibility", "content", "attachments", "allow_new_reactions", "created_at", "updated_at"}
}

func (m *messageMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MessageMapper : Échec de la sérialisation", err)
	}

	var msg message_models.MessagePayload
	if err := json.Unmarshal(jsonBytes, &msg); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MessageMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : SÉRIALISATION DES COLONNES JSONB ET NULLS ─────────────────
	attachJSON, err := json.Marshal(msg.Attachments)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MessageMapper : Échec de la sérialisation de attachments", err)
	}

	var contentDB any = msg.Content
	if msg.Content == "" {
		contentDB = nil
	}

	var attachDB any = string(attachJSON)
	if len(msg.Attachments) == 0 {
		attachDB = nil
	}

	// ── ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{
		msg.ID, msg.ConversationID, msg.SenderID, msg.MessageType, msg.Visibility, contentDB, attachDB, msg.AllowNewReactions, msg.CreatedAt, msg.UpdatedAt,
	}, nil
}

func (m *messageMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : RÉACTIONS AUX MESSAGES (messaging.message_reactions)
// ============================================================================
type messageReactionMapper struct{}

func (m *messageReactionMapper) TableName() string { return "messaging.message_reactions" }

func (m *messageReactionMapper) Columns() []string {
	return []string{"id", "message_id", "user_id", "reaction", "created_at"}
}

func (m *messageReactionMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MessageReactionMapper : Échec de la sérialisation", err)
	}

	var r message_models.MessageReactionPayload
	if err := json.Unmarshal(jsonBytes, &r); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MessageReactionMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{r.ID, r.MessageID, r.UserID, r.Reaction, r.CreatedAt}, nil
}

func (m *messageReactionMapper) BuildUpdateQuery(_ string) string {
	// L'Update des réactions est géré via un UPSERT explicite dans postgres_batch.go
	return ""
}

// ============================================================================
// MAPPER : CONVERSATIONS (messaging.conversations)
// ============================================================================
type conversationMapper struct{}

func (m *conversationMapper) TableName() string { return "messaging.conversations" }

func (m *conversationMapper) Columns() []string {
	return []string{"id", "type", "title", "description", "avatar_id", "last_message_id", "state", "settings", "external_link", "lang", "is_partner", "pin_slot", "created_at", "updated_at"}
}

func (m *conversationMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ConversationMapper : Échec de la sérialisation", err)
	}

	var c conversation_models.ConversationPayload
	if err := json.Unmarshal(jsonBytes, &c); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ConversationMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : SÉRIALISATION DES COLONNES JSONB ET NULLS ─────────────────
	var titleDB any = c.Title
	if c.Title == "" {
		titleDB = nil
	}

	var lastMsgDB any = c.LastMessageID
	if c.LastMessageID == 0 {
		lastMsgDB = nil
	}

	var descDB any = c.Description
	if c.Description == "" {
		descDB = nil
	}

	var avatarDB any = c.AvatarID
	if c.AvatarID == 0 {
		avatarDB = nil
	}

	var langDB any = c.Lang
	if c.Lang == "" {
		langDB = nil
	}

	var pinSlotDB any
	if c.PinSlot > 0 {
		pinSlotDB = c.PinSlot
	}

	settingsJSON, err := json.Marshal(c.Settings)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ConversationMapper : Échec de la sérialisation de settings", err)
	}
	var settingsDB any = string(settingsJSON)

	linkJSON, err := json.Marshal(c.ExternalLink)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ConversationMapper : Échec de la sérialisation de external_link", err)
	}
	var linkDB any = string(linkJSON)

	// ── ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{c.ID, c.Type, titleDB, descDB, avatarDB, lastMsgDB, c.State, settingsDB, linkDB, langDB, c.IsPartner, pinSlotDB, c.CreatedAt, c.UpdatedAt}, nil
}

func (m *conversationMapper) BuildUpdateQuery(t string) string {
	return buildGenericUpdateQuery(m.TableName(), t, m.Columns())
}

// ============================================================================
// MAPPER : MEMBRES (messaging.members)
// ============================================================================
type memberMapper struct{}

func (m *memberMapper) TableName() string { return "messaging.members" }

func (m *memberMapper) Columns() []string {
	return []string{
		"id", "conversation_id", "user_id", "role", "settings",
		"joined_at", "unread_count", "frozen_message_id",
		"last_read_message_id", "created_at", "updated_at",
	}
}

func (m *memberMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MemberMapper : Échec de la sérialisation", err)
	}

	var mem member_models.MemberPayload
	if err := json.Unmarshal(jsonBytes, &mem); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MemberMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : SÉRIALISATION DES COLONNES JSONB ET NULLS ─────────────────
	settingsJSON, err := json.Marshal(mem.Settings)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MemberMapper : Échec de la sérialisation de settings", err)
	}
	var settingsDB any = string(settingsJSON)

	var frozenDB any = mem.FrozenMessageID
	if mem.FrozenMessageID == 0 {
		frozenDB = nil
	}

	var lastReadDB any = mem.LastReadMessageID
	if mem.LastReadMessageID == 0 {
		lastReadDB = nil
	}

	// ── ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	return []any{
		mem.ID,
		mem.ConversationID,
		mem.UserID,
		mem.Role,
		settingsDB,
		mem.JoinedAt,
		mem.UnreadCount,
		frozenDB,
		lastReadDB,
		mem.CreatedAt,
		mem.UpdatedAt,
	}, nil
}

func (m *memberMapper) BuildUpdateQuery(t string) string {
	return buildGenericUpdateQuery(m.TableName(), t, m.Columns())
}

// ############################################################################
// # SCHÉMA : MODÉRATION (Signalements)
// ############################################################################

// ============================================================================
// MAPPER : SIGNALEMENTS (moderation.reports)
// ============================================================================
type reportMapper struct{}

func (m *reportMapper) TableName() string { return "moderation.reports" }

func (m *reportMapper) Columns() []string {
	return []string{
		"id", "reporter_id", "report_origin", "target_type", "target_ids",
		"target_owner_id", "author_trust_score", "ia_score_max", "accumulated_report_score", "report_count",
		"category", "reason", "rationale", "state", "importance", "created_at", "updated_at",
	}
}

func (m *reportMapper) ToRow(data any) ([]any, error) {
	// ── ÉTAPE 1 : DÉSÉRIALISATION ───────────────────────────────────────────
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ReportMapper : Échec de la sérialisation", err)
	}

	var r report_models.ReportPayload
	if err := json.Unmarshal(jsonBytes, &r); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ReportMapper : Échec de la désérialisation", err)
	}

	// ── ÉTAPE 2 : TRANSLATION DES VALEURS NULLES ────────────────────────────
	var reasonDB any = r.Reason
	if r.Reason == "" {
		reasonDB = nil
	}

	var rationaleDB any = r.Rationale
	if r.Rationale == "" {
		rationaleDB = nil
	}

	// ── ÉTAPE 3 : FORMATAGE DE LA LIGNE SQL ─────────────────────────────────
	var reporterDB any = r.ReporterID
	if r.ReporterID <= 0 {
		reporterDB = nil // NULL en base lorsque le signalement est émis par le robot IA (évite la FK sur auth.users)
	}
	reportCount := r.ReportCount
	if reportCount <= 0 {
		reportCount = 1
	}
	return []any{
		r.ID, reporterDB, r.ReportOrigin, r.TargetType, pq.Array(r.TargetIDs),
		r.TargetOwnerID, r.AuthorTrustScore, r.IAScoreMax, r.AccumulatedReportScore, reportCount,
		r.Category, reasonDB, rationaleDB, r.State, r.Importance, r.CreatedAt, r.UpdatedAt,
	}, nil
}

func (m *reportMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : POINTS D'INTÉRÊT (content.pois)
// ============================================================================
type poiMapper struct{}

func (m *poiMapper) TableName() string { return "content.pois" }

func (m *poiMapper) Columns() []string {
	return []string{
		"id", "type", "title", "description", "latitude", "longitude", "address",
		"phone", "website", "rating", "comment_count", "media_ids",
		"google_maps_link", "apple_maps_link", "visibility", "created_at", "updated_at",
	}
}

func (m *poiMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIMapper : Échec de la sérialisation", err)
	}

	var p map_models.POIPayload
	if err := json.Unmarshal(jsonBytes, &p); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIMapper : Échec de la désérialisation", err)
	}

	var phoneDB any = p.Phone
	if p.Phone == "" {
		phoneDB = nil
	}

	var websiteDB any = p.Website
	if p.Website == "" {
		websiteDB = nil
	}

	var googleMapsDB any = p.GoogleMapsLink
	if p.GoogleMapsLink == "" {
		googleMapsDB = nil
	}

	var appleMapsDB any = p.AppleMapsLink
	if p.AppleMapsLink == "" {
		appleMapsDB = nil
	}

	mediaIDs := p.MediaIDs
	if mediaIDs == nil {
		mediaIDs = []int64{}
	}

	return []any{
		p.ID, p.Type, p.Title, p.Description, p.Latitude, p.Longitude, p.Address,
		phoneDB, websiteDB, p.Rating, p.CommentCount, pq.Array(mediaIDs),
		googleMapsDB, appleMapsDB, p.Visibility, p.CreatedAt, p.UpdatedAt,
	}, nil
}

func (m *poiMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : AVIS & NOTES POI (content.poi_reviews)
// ============================================================================
type poiReviewMapper struct{}

func (m *poiReviewMapper) TableName() string { return "content.poi_reviews" }

func (m *poiReviewMapper) Columns() []string {
	return []string{"id", "poi_id", "user_id", "rating", "content", "visibility", "created_at", "updated_at"}
}

func (m *poiReviewMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIReviewMapper : Échec de la sérialisation", err)
	}

	var r map_models.POIReviewPayload
	if err := json.Unmarshal(jsonBytes, &r); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIReviewMapper : Échec de la désérialisation", err)
	}

	return []any{r.ID, r.POIID, r.UserID, r.Rating, r.Content, r.Visibility, r.CreatedAt, r.UpdatedAt}, nil
}

func (m *poiReviewMapper) BuildUpdateQuery(tempTable string) string {
	return buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
}

// ============================================================================
// MAPPER : ARTICLES MARKDOWN (content.articles)
// ============================================================================
type articleMapper struct{}

func (m *articleMapper) TableName() string { return "content.articles" }

func (m *articleMapper) Columns() []string {
	return []string{
		"id", "title", "summary", "cover_media_id", "markdown_media_id",
		"attachment_media_ids", "partner_url", "visibility", "expires_at", "created_at", "updated_at",
	}
}

func (m *articleMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ArticleMapper : Échec de la sérialisation", err)
	}

	var a article_models.ArticlePayload
	if err := json.Unmarshal(jsonBytes, &a); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ArticleMapper : Échec de la désérialisation", err)
	}

	var coverDB any = a.CoverMediaID
	if a.CoverMediaID <= 0 {
		coverDB = nil
	}

	var markdownDB any = a.MarkdownMediaID
	if a.MarkdownMediaID <= 0 {
		markdownDB = nil
	}

	var partnerURLDB any = a.PartnerURL
	if a.PartnerURL == "" {
		partnerURLDB = nil
	}

	var expiresAtDB any
	if a.ExpiresAt != nil && *a.ExpiresAt > 0 {
		expiresAtDB = *a.ExpiresAt
	}

	attachments := a.AttachmentMediaIDs
	if attachments == nil {
		attachments = []int64{}
	}

	return []any{
		a.ID, a.Title, a.Summary, coverDB, markdownDB,
		pq.Array(attachments), partnerURLDB, a.Visibility, expiresAtDB, a.CreatedAt, a.UpdatedAt,
	}, nil
}

func (m *articleMapper) BuildUpdateQuery(tempTable string) string {
	baseQuery := buildGenericUpdateQuery(m.TableName(), tempTable, m.Columns())
	return fmt.Sprintf(
		"%s AND %s.updated_at <= %s.updated_at AND %s.visibility >= 0",
		baseQuery, m.TableName(), tempTable, m.TableName(),
	)
}

// ############################################################################
// # SCHÉMA : COMPLIANCE (Journaux techniques LCEN Décret 2021-1362)
// ############################################################################

// lcenLogMapper persiste en mode append-only haute performance (pq.CopyIn) dans
// la table partitionnée PostgreSQL compliance.lcen_activity_logs.
type lcenLogMapper struct{}

func (m *lcenLogMapper) TableName() string { return "compliance.lcen_activity_logs" }

func (m *lcenLogMapper) Columns() []string {
	return []string{
		"id", "user_id", "session_id", "ip_addr", "source_port",
		"action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at",
	}
}

func (m *lcenLogMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "LCENLogMapper : Échec de la sérialisation", err)
	}
	var l compliance_models.LCENActivityLogPayload
	if err := json.Unmarshal(jsonBytes, &l); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "LCENLogMapper : Échec de la désérialisation", err)
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}

	var sessionDB any
	if l.SessionID > 0 {
		sessionDB = l.SessionID
	}
	var uaDB any
	if l.UserAgentHash != "" {
		uaDB = l.UserAgentHash
	}

	return []any{
		l.ID, l.UserID, sessionDB, l.IPAddr, l.SourcePort,
		l.ActionType, l.EntityType, l.EntityID, uaDB, l.OccurredAt,
	}, nil
}

// BuildUpdateQuery retourne une requête no-op car compliance.lcen_activity_logs est append-only (immuable).
func (m *lcenLogMapper) BuildUpdateQuery(tempTable string) string {
	return fmt.Sprintf("SELECT 1 FROM %s WHERE FALSE", tempTable)
}

// ============================================================================
// MAPPER : WATERMARK DELIVERIES (content.watermark_deliveries)
// ============================================================================
// Utilisé exclusivement pour les mises à jour asynchrones non-critiques post-rendu
// (rendered_at, status, last_render_duration_ms, last_error_code).
// L'allocation de baux HiLo et la résolution canonique initiale passent TOUJOURS
// par une transaction PostgreSQL synchrone dans watermark_ingest_service.

type watermarkDeliveryMapper struct{}

func (m *watermarkDeliveryMapper) TableName() string { return "content.watermark_deliveries" }

func (m *watermarkDeliveryMapper) Columns() []string {
	return []string{
		"watermark_id", "rendered_at", "status", "last_render_duration_ms", "last_error_code", "updated_at",
	}
}

func (m *watermarkDeliveryMapper) ToRow(data any) ([]any, error) {
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "WatermarkDeliveryMapper : Échec de la sérialisation", err)
	}
	var ev watermark_models.WatermarkDeliveryRenderEventPayload
	if err := json.Unmarshal(jsonBytes, &ev); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "WatermarkDeliveryMapper : Échec de la désérialisation", err)
	}
	if err := ev.Validate(); err != nil {
		return nil, err
	}
	var errCodeDB any
	if ev.ErrorCode != "" {
		errCodeDB = ev.ErrorCode
	}
	return []any{
		ev.WatermarkID, ev.RenderedAtMs, ev.Status, ev.DurationMs, errCodeDB, ev.RenderedAtMs,
	}, nil
}

func (m *watermarkDeliveryMapper) BuildUpdateQuery(tempTable string) string {
	return fmt.Sprintf(
		"UPDATE content.watermark_deliveries wd SET rendered_at = COALESCE(wd.rendered_at, %s.rendered_at), status = CASE WHEN wd.status = 2 THEN 2 ELSE %s.status END, last_render_duration_ms = %s.last_render_duration_ms, last_error_code = %s.last_error_code, updated_at = GREATEST(wd.updated_at, %s.updated_at) FROM %s WHERE wd.watermark_id = %s.watermark_id",
		tempTable, tempTable, tempTable, tempTable, tempTable, tempTable, tempTable,
	)
}

// ============================================================================
// UTILITAIRES DE REQUÊTES GÉNÉRIQUES
// ============================================================================

// buildGenericUpdateQuery génère dynamiquement la requête SQL de fusion
// "UPDATE ... FROM temp_table" en respectant la structure de la table cible.
// Cette méthode est utilisée pour le Slow Path (Bulk Update) dans PostgreSQL.
func buildGenericUpdateQuery(tableName, tempTable string, columns []string) string {
	var sets []string

	// On lie chaque colonne à sa version dans la table temporaire
	for _, c := range columns {
		if c == "id" {
			continue // Sécurité : On ne met jamais à jour la Primary Key
		}
		sets = append(sets, fmt.Sprintf("%s = %s.%s", c, tempTable, c))
	}

	return fmt.Sprintf(
		"UPDATE %s SET %s FROM %s WHERE %s.id = %s.id",
		tableName, strings.Join(sets, ", "), tempTable, tableName, tempTable,
	)
}
