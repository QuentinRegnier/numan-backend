package postgres

import (
	"context"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncRegisterSteganoBan inscrit définitivement l'identifiant stéganographique d'un utilisateur banni
// ainsi que les empreintes HMAC de son email/téléphone et sa date d'expiration RGPD éventuelle.
func FuncRegisterSteganoBan(
	ctx context.Context,
	userID int64,
	steganoID string,
	reason string,
	sourcePostID int64,
	emailHash string,
	phoneHash string,
	expiresAtMs int64,
) error {
	if postgres.WriteDB() == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	var postArg any
	if sourcePostID > 0 {
		postArg = sourcePostID
	}
	var emailArg any
	if h := strings.TrimSpace(emailHash); h != "" {
		emailArg = h
	}
	var phoneArg any
	if h := strings.TrimSpace(phoneHash); h != "" {
		phoneArg = h
	}
	var expiresArg any
	if expiresAtMs > 0 {
		expiresArg = expiresAtMs
	}
	const query = `SELECT moderation.func_register_stegano_ban($1, $2, $3, $4, $5, $6, $7)`
	if _, err := postgres.WriteDB().ExecContext(ctx, query, userID, steganoID, reason, postArg, emailArg, phoneArg, expiresArg); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'enregistrer le bannissement stéganographique.",
			err,
		)
	}
	return nil
}
