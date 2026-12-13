package postgres

import (
	"context"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// BannedDeviceRef représente un identifiant d'appareil banni retourné lors d'une purge RGPD.
type BannedDeviceRef struct {
	DeviceHash string
	DeviceType string
}

// BannedMediaPDQCandidate représente une empreinte PDQ associée à un compte hard-banni.
type BannedMediaPDQCandidate struct {
	BlobID  int64
	OwnerID int64
	SHA256  string
	PDQHash []byte
}

// FuncIsIdentityBanned vérifie en L3 PostgreSQL si un email_hash ou un phone_hash correspond à un Hard Ban actif.
func FuncIsIdentityBanned(ctx context.Context, emailHash, phoneHash string, nowMs int64) (bool, error) {
	if pgInfra.ReadDB() == nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	e := strings.TrimSpace(emailHash)
	p := strings.TrimSpace(phoneHash)
	if e == "" && p == "" {
		return false, nil
	}
	const query = `SELECT moderation.func_is_identity_banned($1, $2, $3)`
	var banned bool
	if err := pgInfra.ReadDB().QueryRowContext(ctx, query, e, p, nowMs).Scan(&banned); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier le statut de bannissement d'identité.",
			err,
		)
	}
	return banned, nil
}

// FuncRegisterBannedDevice persiste en L3 PostgreSQL un identifiant d'appareil banni (Firebase Installation ID / hardware hash) avec expiration RGPD.
func FuncRegisterBannedDevice(ctx context.Context, deviceHash, deviceType string, userID int64, reason string, expiresAtMs int64) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	cleanHash := strings.TrimSpace(deviceHash)
	if cleanHash == "" {
		return nil
	}
	var expiresArg any
	if expiresAtMs > 0 {
		expiresArg = expiresAtMs
	}
	const query = `SELECT moderation.func_register_banned_device($1, $2, $3, $4, $5)`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, query, cleanHash, strings.TrimSpace(deviceType), userID, reason, expiresArg); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'enregistrer l'appareil banni.",
			err,
		)
	}
	return nil
}

// FuncIsDeviceBanned vérifie en L3 PostgreSQL si un identifiant d'appareil est actuellement banni.
func FuncIsDeviceBanned(ctx context.Context, deviceHash, deviceType string, nowMs int64) (bool, error) {
	if pgInfra.ReadDB() == nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	cleanHash := strings.TrimSpace(deviceHash)
	if cleanHash == "" {
		return false, nil
	}
	const query = `SELECT moderation.func_is_device_banned($1, $2, $3)`
	var banned bool
	if err := pgInfra.ReadDB().QueryRowContext(ctx, query, cleanHash, strings.TrimSpace(deviceType), nowMs).Scan(&banned); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier le statut de bannissement de l'appareil.",
			err,
		)
	}
	return banned, nil
}

// FuncPurgeExpiredBannedDevices supprime les appareils bannis expirés (RGPD) et retourne leurs clés pour nettoyage Redis.
func FuncPurgeExpiredBannedDevices(ctx context.Context, nowMs int64, limit int) ([]BannedDeviceRef, error) {
	if pgInfra.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if limit <= 0 {
		limit = 1000
	}
	const query = `SELECT device_hash, device_type FROM moderation.func_purge_expired_banned_devices($1, $2)`
	rows, err := pgInfra.WriteDB().QueryContext(ctx, query, nowMs, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de purger les appareils bannis expirés.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_purge_expired_banned_devices").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	var refs []BannedDeviceRef
	for rows.Next() {
		var r BannedDeviceRef
		if errScan := rows.Scan(&r.DeviceHash, &r.DeviceType); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Erreur de lecture des appareils bannis expirés.",
				errScan,
			)
		}
		refs = append(refs, r)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur d'itération sur les appareils bannis expirés.",
			errRows,
		)
	}
	return refs, nil
}

// FuncRegisterBannedCertification enregistre en L3 PostgreSQL le hash HMAC d'une certification officielle d'un compte hard-banni.
func FuncRegisterBannedCertification(ctx context.Context, certHash string, userID int64, provider, reason string, expiresAtMs int64) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	cleanHash := strings.TrimSpace(certHash)
	if cleanHash == "" {
		return nil
	}
	var expiresArg any
	if expiresAtMs > 0 {
		expiresArg = expiresAtMs
	}
	const query = `SELECT moderation.func_register_banned_certification($1, $2, $3, $4, $5)`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, query, cleanHash, userID, strings.TrimSpace(provider), reason, expiresArg); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'enregistrer la certification bannie.",
			err,
		)
	}
	return nil
}

// FuncIsCertificationBanned vérifie en L3 PostgreSQL si un hash de certification appartient à un compte hard-banni.
func FuncIsCertificationBanned(ctx context.Context, certHash string, nowMs int64) (bool, error) {
	if pgInfra.ReadDB() == nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	cleanHash := strings.TrimSpace(certHash)
	if cleanHash == "" {
		return false, nil
	}
	const query = `SELECT moderation.func_is_certification_banned($1, $2)`
	var banned bool
	if err := pgInfra.ReadDB().QueryRowContext(ctx, query, cleanHash, nowMs).Scan(&banned); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier le statut de la certification.",
			err,
		)
	}
	return banned, nil
}

// FuncPurgeExpiredBannedCertifications supprime les certifications bannies expirées (RGPD) et retourne leurs hashes.
func FuncPurgeExpiredBannedCertifications(ctx context.Context, nowMs int64, limit int) ([]string, error) {
	if pgInfra.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if limit <= 0 {
		limit = 1000
	}
	const query = `SELECT cert_hash FROM moderation.func_purge_expired_banned_certifications($1, $2)`
	rows, err := pgInfra.WriteDB().QueryContext(ctx, query, nowMs, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de purger les certifications bannies expirées.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_purge_expired_banned_certifications").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	var hashes []string
	for rows.Next() {
		var h string
		if errScan := rows.Scan(&h); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Erreur de lecture des certifications bannies expirées.",
				errScan,
			)
		}
		hashes = append(hashes, h)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur d'itération sur les certifications bannies expirées.",
			errRows,
		)
	}
	return hashes, nil
}

// FuncListBannedUserMediaPDQ liste par keyset les empreintes perceptuelles PDQ des médias appartenant à des comptes hard-bannis.
func FuncListBannedUserMediaPDQ(ctx context.Context, afterBlobID int64, limit int) ([]BannedMediaPDQCandidate, error) {
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if limit <= 0 {
		limit = 500
	}
	const query = `SELECT blob_id, owner_id, sha256, pdq_hash FROM content.func_list_banned_user_media_pdq($1, $2)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, afterBlobID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lister les empreintes visuelles des comptes bannis.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_list_banned_user_media_pdq").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]BannedMediaPDQCandidate, 0)
	for rows.Next() {
		var c BannedMediaPDQCandidate
		if errScan := rows.Scan(&c.BlobID, &c.OwnerID, &c.SHA256, &c.PDQHash); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire une empreinte visuelle bannie.",
				errScan,
			)
		}
		items = append(items, c)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur d'itération sur les empreintes visuelles bannies.",
			errRows,
		)
	}
	return items, nil
}
