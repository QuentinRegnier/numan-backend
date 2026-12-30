package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// UserDomainRevisions regroupe les 4 révisions logiques par domaine d'un utilisateur (NL-11).
// Représentation par valeur pure (zéro pointeur manuel).
type UserDomainRevisions struct {
	ProfileRev      int64 `json:"profile_rev"`
	SettingsRev     int64 `json:"settings_rev"`
	PermissionsRev  int64 `json:"permissions_rev"`
	InteractionsRev int64 `json:"interactions_rev"`
	UpdatedAt       int64 `json:"updated_at,omitempty"`
}

// ConvDomainRevisions regroupe les révisions logiques et l'aperçu déterministe 4 membres d'une conversation (NL-11).
type ConvDomainRevisions struct {
	ConvMetaRev      int64   `json:"conv_meta_rev"`
	ConvMembersRev   int64   `json:"conv_members_rev"`
	PreviewMemberIDs []int64 `json:"preview_member_ids,omitempty"`
	PreviewRev       int64   `json:"preview_rev"`
	DeletedAt        int64   `json:"deleted_at,omitempty"`
	UpdatedAt        int64   `json:"updated_at,omitempty"`
}

// FuncGetUserDomainRevisions lit les révisions durables d'un utilisateur depuis PostgreSQL L3.
func FuncGetUserDomainRevisions(ctx context.Context, userID int64) (UserDomainRevisions, bool, error) {
	if pgInfra.ReadDB() == nil {
		return UserDomainRevisions{}, false, nil
	}
	const query = `SELECT profile_rev, settings_rev, permissions_rev, interactions_rev, updated_at FROM auth.func_get_user_domain_revisions($1)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, userID)
	if err != nil {
		return UserDomainRevisions{}, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire les révisions utilisateur.", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		return UserDomainRevisions{ProfileRev: 1, SettingsRev: 1, PermissionsRev: 1, InteractionsRev: 1}, false, rows.Err()
	}
	var out UserDomainRevisions
	if errScan := rows.Scan(&out.ProfileRev, &out.SettingsRev, &out.PermissionsRev, &out.InteractionsRev, &out.UpdatedAt); errScan != nil {
		return UserDomainRevisions{}, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur décodage révisions utilisateur.", errScan)
	}
	return out, true, nil
}

// FuncBumpUserDomainRevision incrémente atomiquement et durablement une révision de domaine utilisateur dans PostgreSQL L3.
func FuncBumpUserDomainRevision(ctx context.Context, userID int64, domainName string, nowMs int64) (int64, int64, error) {
	if pgInfra.WriteDB() == nil {
		return 0, 0, nil
	}
	const query = `SELECT prev_rev, new_rev FROM auth.func_bump_user_domain_revision($1, $2, $3)`
	var prevRev, newRev int64
	if err := pgInfra.WriteDB().QueryRowContext(ctx, query, userID, domainName, nowMs).Scan(&prevRev, &newRev); err != nil {
		return 0, 0, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'incrémenter la révision de domaine utilisateur.", err)
	}
	return prevRev, newRev, nil
}

// FuncGetConvDomainRevisions lit les révisions durables d'une conversation depuis PostgreSQL L3.
func FuncGetConvDomainRevisions(ctx context.Context, convID int64) (ConvDomainRevisions, bool, error) {
	if pgInfra.ReadDB() == nil {
		return ConvDomainRevisions{}, false, nil
	}
	const query = `SELECT conv_meta_rev, conv_members_rev, preview_member_ids, preview_rev, deleted_at, updated_at FROM messaging.func_get_conv_domain_revisions($1)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, convID)
	if err != nil {
		return ConvDomainRevisions{}, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire les révisions de conversation.", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		return ConvDomainRevisions{ConvMetaRev: 1, ConvMembersRev: 1, PreviewRev: 1}, false, rows.Err()
	}
	var out ConvDomainRevisions
	var previewIDs pq.Int64Array
	if errScan := rows.Scan(&out.ConvMetaRev, &out.ConvMembersRev, &previewIDs, &out.PreviewRev, &out.DeletedAt, &out.UpdatedAt); errScan != nil {
		return ConvDomainRevisions{}, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur décodage révisions de conversation.", errScan)
	}
	out.PreviewMemberIDs = []int64(previewIDs)
	return out, true, nil
}

// FuncBumpConvDomainRevision incrémente atomiquement et durablement une révision de conversation dans PostgreSQL L3.
func FuncBumpConvDomainRevision(ctx context.Context, convID int64, domainName string, nowMs int64) (int64, int64, error) {
	if pgInfra.WriteDB() == nil {
		return 0, 0, nil
	}
	const query = `SELECT prev_rev, new_rev FROM messaging.func_bump_conv_domain_revision($1, $2, $3)`
	var prevRev, newRev int64
	if err := pgInfra.WriteDB().QueryRowContext(ctx, query, convID, domainName, nowMs).Scan(&prevRev, &newRev); err != nil {
		return 0, 0, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'incrémenter la révision de conversation.", err)
	}
	return prevRev, newRev, nil
}

// FuncSetConvAvatarPreview persiste la sélection déterministe (<= 4 membres) et incrémente preview_rev si elle change.
func FuncSetConvAvatarPreview(ctx context.Context, convID int64, previewMemberIDs []int64, nowMs int64) (int64, error) {
	if pgInfra.WriteDB() == nil {
		return 1, nil
	}
	const query = `SELECT messaging.func_set_conv_avatar_preview($1, $2, $3)`
	var rev int64
	if err := pgInfra.WriteDB().QueryRowContext(ctx, query, convID, pq.Array(previewMemberIDs), nowMs).Scan(&rev); err != nil {
		return 0, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de persister l'aperçu des avatars de conversation.", err)
	}
	return rev, nil
}
