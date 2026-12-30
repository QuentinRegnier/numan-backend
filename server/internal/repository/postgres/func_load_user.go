package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	json "github.com/goccy/go-json"
	"github.com/lib/pq"
)

func FuncLoadUser(ctx context.Context, ID int64, Username string, Email string, Phone string) (auth_models.UserPayload, error) {
	if postgres.ReadDB() == nil {
		return auth_models.UserPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	var argID, argUsername, argEmail, argPhone any
	if ID != -1 {
		argID = ID
	}
	if Username != "" {
		argUsername = Username
	}
	if Email != "" {
		argEmail = Email
	}
	if Phone != "" {
		argPhone = Phone
	}

	sqlStatement := `SELECT * FROM auth.func_load_user($1, $2, $3, $4)`
	rows, err := postgres.ReadDB().QueryContext(ctx, sqlStatement, argID, argUsername, argEmail, argPhone)
	if err != nil {
		return auth_models.UserPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les données de l'utilisateur.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_user").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return auth_models.UserPayload{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les données de l'utilisateur.",
				err,
			)
		}
		return auth_models.UserPayload{}, nil
	}

	var res auth_models.UserPayload
	var birthdateRaw, banReason, firstName, lastName, bio, location, school, work, totpSecret sql.NullString
	var profilePicID sql.NullInt64
	var banExpiresAt sql.NullTime
	var createdAt, updatedAt time.Time

	if err := rows.Scan(
		&res.ID, &res.Username, &res.Email, &res.EmailVerified, &res.Phone, &res.PhoneVerified,
		&res.PasswordHash, &firstName, &lastName, &birthdateRaw, &res.Sex, &bio,
		&profilePicID, &res.Grade, &location, &school, &work, &res.Badges,
		&res.Desactivated, &res.Banned, &banReason, &banExpiresAt, &createdAt, &updatedAt,
		&res.TwoFactorEnabled, &res.TwoFactorMethod, &totpSecret,
		&res.TrustScore, &res.LastInfractionAt,
	); err != nil {
		return auth_models.UserPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire les données de l'utilisateur.",
			err,
		)
	}

	if birthdateRaw.Valid {
		if t, errTime := time.Parse(time.RFC3339, birthdateRaw.String); errTime == nil {
			res.Birthdate = domain.TimeToMillis(t)
		} else if t2, errTime2 := time.Parse("02012006", birthdateRaw.String); errTime2 == nil {
			res.Birthdate = domain.TimeToMillis(t2)
		}
	}
	if profilePicID.Valid {
		res.ProfilePictureID = profilePicID.Int64
	}
	if banReason.Valid {
		res.BanReason = banReason.String
	}
	if banExpiresAt.Valid {
		res.BanExpiresAt = domain.TimeToMillis(banExpiresAt.Time)
	}
	if firstName.Valid {
		res.FirstName = firstName.String
	}
	if lastName.Valid {
		res.LastName = lastName.String
	}
	if bio.Valid {
		res.Bio = bio.String
	}
	if location.Valid {
		res.Location = location.String
	}
	if school.Valid {
		res.School = school.String
	}
	if work.Valid {
		res.Work = work.String
	}
	if totpSecret.Valid {
		res.TOTPSecret = totpSecret.String
	}
	res.CreatedAt = domain.TimeToMillis(createdAt)
	res.UpdatedAt = domain.TimeToMillis(updatedAt)

	return res, nil
}

// FuncLoadUsersByIDs charge un lot complet d'utilisateurs depuis auth.users_l3 en 1 seule requête SQL
// (identique en colonnes et normalisation à auth.func_load_user).
func FuncLoadUsersByIDs(ctx context.Context, userIDs []int64) ([]auth_models.UserPayload, error) {
	if len(userIDs) == 0 {
		return []auth_models.UserPayload{}, nil
	}
	db := postgres.ReadDB()
	if db == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const sqlStatement = `SELECT * FROM auth.users_l3 WHERE id = ANY($1)`
	rows, err := db.QueryContext(ctx, sqlStatement, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les utilisateurs en lot.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_users_by_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	users := make([]auth_models.UserPayload, 0, len(userIDs))
	for rows.Next() {
		var res auth_models.UserPayload
		var birthdateRaw, banReason, firstName, lastName, bio, location, school, work, totpSecret sql.NullString
		var profilePicID sql.NullInt64
		var banExpiresAt sql.NullTime
		var createdAt, updatedAt time.Time

		if errScan := rows.Scan(
			&res.ID, &res.Username, &res.Email, &res.EmailVerified, &res.Phone, &res.PhoneVerified,
			&res.PasswordHash, &firstName, &lastName, &birthdateRaw, &res.Sex, &bio,
			&profilePicID, &res.Grade, &location, &school, &work, &res.Badges,
			&res.Desactivated, &res.Banned, &banReason, &banExpiresAt, &createdAt, &updatedAt,
			&res.TwoFactorEnabled, &res.TwoFactorMethod, &totpSecret,
			&res.TrustScore, &res.LastInfractionAt,
		); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les utilisateurs en lot.",
				errScan,
			)
		}

		if birthdateRaw.Valid {
			if t, errTime := time.Parse(time.RFC3339, birthdateRaw.String); errTime == nil {
				res.Birthdate = domain.TimeToMillis(t)
			} else if t2, errTime2 := time.Parse("02012006", birthdateRaw.String); errTime2 == nil {
				res.Birthdate = domain.TimeToMillis(t2)
			}
		}
		if profilePicID.Valid {
			res.ProfilePictureID = profilePicID.Int64
		}
		if banReason.Valid {
			res.BanReason = banReason.String
		}
		if banExpiresAt.Valid {
			res.BanExpiresAt = domain.TimeToMillis(banExpiresAt.Time)
		}
		if firstName.Valid {
			res.FirstName = firstName.String
		}
		if lastName.Valid {
			res.LastName = lastName.String
		}
		if bio.Valid {
			res.Bio = bio.String
		}
		if location.Valid {
			res.Location = location.String
		}
		if school.Valid {
			res.School = school.String
		}
		if work.Valid {
			res.Work = work.String
		}
		if totpSecret.Valid {
			res.TOTPSecret = totpSecret.String
		}
		res.CreatedAt = domain.TimeToMillis(createdAt)
		res.UpdatedAt = domain.TimeToMillis(updatedAt)

		users = append(users, res)
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les utilisateurs en lot.",
			errErr,
		)
	}
	return users, nil
}

// FuncLoadUsernamesByIDs charge uniquement (id, username) en 1 requête SQL pour un lot d'identifiants.
func FuncLoadUsernamesByIDs(ctx context.Context, userIDs []int64) (map[int64]string, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	db := postgres.ReadDB()
	if db == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := db.QueryContext(ctx, `SELECT id, username FROM auth.users WHERE id = ANY($1)`, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les noms d'utilisateur.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_usernames_by_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64]string, len(userIDs))
	for rows.Next() {
		var id int64
		var username string
		if errScan := rows.Scan(&id, &username); errScan == nil && username != "" {
			out[id] = username
		}
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les noms d'utilisateur.",
			errErr,
		)
	}
	return out, nil
}

// UserIdentityRow représente (id, username, profile_picture_id) issu d'une requête SQL minimale.
type UserIdentityRow struct {
	ID               int64
	Username         string
	ProfilePictureID int64
}

// FuncLoadUserIdentitiesByIDs charge uniquement (id, username, profile_picture_id) en 1 requête SQL minimale.
func FuncLoadUserIdentitiesByIDs(ctx context.Context, userIDs []int64) (map[int64]UserIdentityRow, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	db := postgres.ReadDB()
	if db == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := db.QueryContext(ctx, `SELECT id, username, COALESCE(profile_picture_id, 0) FROM auth.users WHERE id = ANY($1)`, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les identités utilisateur.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_user_identities_by_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64]UserIdentityRow, len(userIDs))
	for rows.Next() {
		var r UserIdentityRow
		if errScan := rows.Scan(&r.ID, &r.Username, &r.ProfilePictureID); errScan == nil && r.ID > 0 {
			out[r.ID] = r
		}
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les identités utilisateur.",
			errErr,
		)
	}
	return out, nil
}

// UserLiteJoinedRow regroupe le UserLiteRequest complet et les métadonnées d'indexation L1 (lang/banned/desactivated)
// chargés en une seule requête SQL LEFT JOIN entre auth.users et auth.user_settings.
type UserLiteJoinedRow struct {
	Lite         lite_models.UserLiteRequest
	Language     int
	Banned       bool
	Desactivated bool
}

type userLitePrivacyJSON struct {
	ConversationPermission int  `json:"conversation_permission"`
	AddGroupPermission     int  `json:"add_group_permission"`
	HideConnections        int  `json:"hide_connections"`
	ShowOnlineStatus       bool `json:"show_online_status"`
	AllowTagging           int  `json:"allow_tagging"`
	AllowMentions          int  `json:"allow_mentions"`
}

// FuncLoadUsersLiteByIDs charge en 1 seule requête SQL LEFT JOIN les champs exacts de UserLiteRequest
// sans charger password_hash, totp_secret, notifications ni les vecteurs télémétriques 224D.
// Utilise NULLIF(..., '{}'::jsonb) et sql.RawBytes pour éviter les allocations sur badges/privacy vides ou absents.
func FuncLoadUsersLiteByIDs(ctx context.Context, userIDs []int64) ([]UserLiteJoinedRow, error) {
	if len(userIDs) == 0 {
		return []UserLiteJoinedRow{}, nil
	}
	db := postgres.ReadDB()
	if db == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `
		SELECT u.id, u.username, u.first_name, u.last_name,
		       COALESCE(u.profile_picture_id, 0), COALESCE(u.bio, ''),
		       u.grade, u.trust_score, NULLIF(u.badges, '{}'::jsonb), u.desactivated, u.banned,
		       NULLIF(s.privacy, '{}'::jsonb),
		       COALESCE((s.display_and_content->>'language')::int, 0)
		FROM auth.users u
		LEFT JOIN auth.user_settings s ON s.user_id = u.id
		WHERE u.id = ANY($1)`

	rows, err := db.QueryContext(ctx, query, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les profils allégés en lot.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_users_lite_by_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	results := make([]UserLiteJoinedRow, 0, len(userIDs))
	var badgesRaw sql.RawBytes
	var privacyRaw sql.RawBytes
	for rows.Next() {
		var r UserLiteJoinedRow
		badgesRaw = nil
		privacyRaw = nil
		if errScan := rows.Scan(
			&r.Lite.ID, &r.Lite.Username, &r.Lite.FirstName, &r.Lite.LastName,
			&r.Lite.ProfilePictureID, &r.Lite.Bio,
			&r.Lite.Grade, &r.Lite.TrustScore, &badgesRaw, &r.Desactivated, &r.Banned,
			&privacyRaw,
			&r.Language,
		); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les profils allégés en lot.",
				errScan,
			)
		}
		if len(badgesRaw) > 0 {
			if errBadges := r.Lite.Badges.Scan([]byte(badgesRaw)); errBadges != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de lire les badges des profils allégés en lot.",
					errBadges,
				)
			}
		}
		if r.Lite.Badges == nil {
			r.Lite.Badges = lite_models.UserBadges{}
		}
		if len(privacyRaw) > 0 {
			var p userLitePrivacyJSON
			if errPriv := json.Unmarshal(privacyRaw, &p); errPriv == nil {
				r.Lite.ConversationPermission = p.ConversationPermission
				r.Lite.AddGroupPermission = p.AddGroupPermission
				r.Lite.HideConnections = p.HideConnections
				r.Lite.ShowOnlineStatus = p.ShowOnlineStatus
				r.Lite.AllowTagging = p.AllowTagging
				r.Lite.AllowMentions = p.AllowMentions
			}
		}
		if r.Lite.TrustScore == 0 && !r.Banned {
			r.Lite.TrustScore = variables.TrustScoreInitial
		}
		results = append(results, r)
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les profils allégés en lot.",
			errErr,
		)
	}
	return results, nil
}
