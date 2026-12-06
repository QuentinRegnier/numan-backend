package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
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

	args := make([]any, 4)
	if ID != -1 {
		args[0] = ID
	}
	if Username != "" {
		args[1] = Username
	}
	if Email != "" {
		args[2] = Email
	}
	if Phone != "" {
		args[3] = Phone
	}

	sqlStatement := `SELECT * FROM auth.func_load_user($1, $2, $3, $4)`
	rows, err := postgres.ReadDB().QueryContext(ctx, sqlStatement, args...)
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

	dest := []any{
		&res.ID, &res.Username, &res.Email, &res.EmailVerified, &res.Phone, &res.PhoneVerified,
		&res.PasswordHash, &firstName, &lastName, &birthdateRaw, &res.Sex, &bio,
		&profilePicID, &res.Grade, &location, &school, &work, &res.Badges,
		&res.Desactivated, &res.Banned, &banReason, &banExpiresAt, &createdAt, &updatedAt,
		&res.TwoFactorEnabled, &res.TwoFactorMethod, &totpSecret,
		&res.TrustScore, &res.LastInfractionAt,
	}

	if err := rows.Scan(dest...); err != nil {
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
