package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

var (
	emptyPGPasskeys = []two_factor_models.PasskeyPayload{}
	emptyPGBytes    = []byte{}
)

func internPGAttestationType(raw sql.RawBytes) string {
	switch string(raw) {
	case "":
		return ""
	case "none":
		return "none"
	case "packed":
		return "packed"
	case "direct":
		return "direct"
	case "indirect":
		return "indirect"
	case "enterprise":
		return "enterprise"
	default:
		return string(raw)
	}
}

func internPGTransportBytes(tok []byte) string {
	switch string(tok) {
	case "internal":
		return "internal"
	case "usb":
		return "usb"
	case "nfc":
		return "nfc"
	case "ble":
		return "ble"
	case "hybrid":
		return "hybrid"
	case "smart-card":
		return "smart-card"
	case "NULL":
		return ""
	default:
		return string(tok)
	}
}

func internPGTransportString(tok string) string {
	switch tok {
	case "internal":
		return "internal"
	case "usb":
		return "usb"
	case "nfc":
		return "nfc"
	case "ble":
		return "ble"
	case "hybrid":
		return "hybrid"
	case "smart-card":
		return "smart-card"
	case "NULL":
		return ""
	default:
		return tok
	}
}

func cloneRawBytesArena(raw sql.RawBytes, arena *[]byte) []byte {
	if raw == nil {
		return nil
	}
	if len(raw) == 0 {
		return emptyPGBytes
	}
	start := len(*arena)
	*arena = append(*arena, raw...)
	end := len(*arena)
	return (*arena)[start:end:end]
}

// passkeyTransportsScanner décode un text[] PostgreSQL vers une arène partagée en internant
// les transports WebAuthn standards, avec repli transparent vers pq.StringArray sur les cas quotés.
type passkeyTransportsScanner struct {
	dst   *[]string
	arena *[]string
}

func (s *passkeyTransportsScanner) Scan(src any) error {
	if src == nil {
		*s.dst = nil
		return nil
	}
	switch v := src.(type) {
	case []byte:
		if len(v) == 2 && v[0] == '{' && v[1] == '}' {
			*s.dst = emptyPGStringSlice
			return nil
		}
		if len(v) >= 2 && v[0] == '{' && v[len(v)-1] == '}' && bytes.IndexAny(v, "\"\\") < 0 {
			inner := v[1 : len(v)-1]
			startArena := len(*s.arena)
			start := 0
			for i := 0; i <= len(inner); i++ {
				if i == len(inner) || inner[i] == ',' {
					*s.arena = append(*s.arena, internPGTransportBytes(inner[start:i]))
					start = i + 1
				}
			}
			endArena := len(*s.arena)
			*s.dst = (*s.arena)[startArena:endArena:endArena]
			return nil
		}
	case string:
		if v == "{}" {
			*s.dst = emptyPGStringSlice
			return nil
		}
		if v == "" {
			*s.dst = nil
			return nil
		}
		if len(v) >= 2 && v[0] == '{' && v[len(v)-1] == '}' && !strings.ContainsAny(v, "\"\\") {
			inner := v[1 : len(v)-1]
			startArena := len(*s.arena)
			start := 0
			for i := 0; i <= len(inner); i++ {
				if i == len(inner) || inner[i] == ',' {
					*s.arena = append(*s.arena, internPGTransportString(inner[start:i]))
					start = i + 1
				}
			}
			endArena := len(*s.arena)
			*s.dst = (*s.arena)[startArena:endArena:endArena]
			return nil
		}
	}
	var fallback pq.StringArray
	if err := fallback.Scan(src); err != nil {
		return err
	}
	*s.dst = []string(fallback)
	return nil
}

// FuncGetUserPasskeys charge toutes les Passkeys d'un utilisateur depuis PostgreSQL (L3).
func FuncGetUserPasskeys(ctx context.Context, userID int64) ([]two_factor_models.PasskeyPayload, error) {
	if postgres.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT id, user_id, credential_id, public_key, attestation_type, aaguid, sign_count, device_name, transports, created_at, updated_at FROM auth.func_get_user_passkeys($1)`

	rows, err := postgres.WriteDB().QueryContext(ctx, query, userID)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les clés d'accès (Passkeys).",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_get_user_passkeys").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	var list []two_factor_models.PasskeyPayload
	var byteArena []byte
	var strArena []string
	var transportsScanner passkeyTransportsScanner
	transportsScanner.arena = &strArena

	for rows.Next() {
		if list == nil {
			list = make([]two_factor_models.PasskeyPayload, 0, 20)
			byteArena = make([]byte, 0, 1024)
			strArena = make([]string, 0, 32)
		}
		var p two_factor_models.PasskeyPayload
		var rawPub sql.RawBytes
		var rawAttest sql.RawBytes
		var rawAAGUID sql.RawBytes
		transportsScanner.dst = &p.Transports

		if errScan := rows.Scan(
			&p.ID,
			&p.UserID,
			&p.CredentialID,
			&rawPub,
			&rawAttest,
			&rawAAGUID,
			&p.SignCount,
			&p.DeviceName,
			&transportsScanner,
			&p.CreatedAt,
			&p.UpdatedAt,
		); errScan != nil {
			continue
		}
		p.PublicKey = cloneRawBytesArena(rawPub, &byteArena)
		p.AttestationType = internPGAttestationType(rawAttest)
		p.AAGUID = cloneRawBytesArena(rawAAGUID, &byteArena)
		list = append(list, p)
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les clés d'accès (Passkeys).",
			err,
		)
	}

	if list == nil {
		return emptyPGPasskeys, nil
	}
	return list, nil
}

// FuncLoadPasskeyUserIDsPaginated retourne les identifiants distincts des utilisateurs possédant
// au moins une Passkey, utilisés pour reconstruire le SET Tier 1 Core passkey:users_with_passkeys au démarrage.
func FuncLoadPasskeyUserIDsPaginated(ctx context.Context, limit int, offset int) ([]int64, error) {
	if postgres.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if limit <= 0 {
		limit = 2000
	}
	if offset < 0 {
		offset = 0
	}

	const query = `SELECT user_id FROM auth.func_load_passkey_user_ids_paginated($1, $2)`
	rows, err := postgres.WriteDB().QueryContext(ctx, query, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger la liste des utilisateurs possédant une Passkey.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_passkey_user_ids_paginated").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	ids := make([]int64, 0, min(limit, 256))
	for rows.Next() {
		var uid int64
		if errScan := rows.Scan(&uid); errScan != nil {
			continue
		}
		ids = append(ids, uid)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les utilisateurs possédant une Passkey.",
			err,
		)
	}
	return ids, nil
}
