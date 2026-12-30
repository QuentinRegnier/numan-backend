package cache_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// UserTrustAndGrade représente les champs minimaux (ID, TrustScore, Grade, Banned)
// décodés depuis UsersLite/UsersAuth/Mongo/Postgres sans allouer les chaînes profil ni charger UserSettings.
type UserTrustAndGrade struct {
	ID         int64
	TrustScore float64 `msgpack:"trust_score"`
	Grade      int
	Banned     bool
}

// DecodeUserTrustAndGradeRaw décode uniquement (ID, TrustScore, Grade, Banned) depuis un payload MsgPack UsersLite brut.
func DecodeUserTrustAndGradeRaw(raw string, fallbackID int64) (UserTrustAndGrade, bool) {
	var u UserTrustAndGrade
	if err := redis.UnmarshalMsgPackString(raw, &u); err != nil {
		return UserTrustAndGrade{}, false
	}
	if u.ID == 0 {
		u.ID = fallbackID
	}
	return u, true
}

// GetUsersTrustAndGradeSlice récupère uniquement (ID, TrustScore, Grade, Banned) pour un lot d'utilisateurs
// selon la cascade stricte L1 UsersLite -> L1 UsersAuth -> L2 MongoDB (projection 4 champs) -> L3 PostgreSQL (4 colonnes),
// sans charger UserSettings ni réhydrater UsersLex/UsersLang.
func GetUsersTrustAndGradeSlice(ctx context.Context, userIDs []int64) ([]UserTrustAndGrade, []bool) {
	return getUsersTrustAndGradeSliceInternal(ctx, userIDs, false)
}

// GetUsersTrustAndGradeSkipL1Lite résout un lot d'utilisateurs dont le L1 UsersLite a déjà été vérifié manquant
// (évite un second aller-retour redondant sur UsersLite), en enchaînant L1 UsersAuth -> L2 Mongo -> L3 Postgres.
func GetUsersTrustAndGradeSkipL1Lite(ctx context.Context, userIDs []int64) ([]UserTrustAndGrade, []bool) {
	return getUsersTrustAndGradeSliceInternal(ctx, userIDs, true)
}

func getUsersTrustAndGradeSliceInternal(ctx context.Context, userIDs []int64, skipL1Lite bool) ([]UserTrustAndGrade, []bool) {
	n := len(userIDs)
	if n == 0 {
		return nil, nil
	}
	results := make([]UserTrustAndGrade, n)
	okFlags := make([]bool, n)

	// 1. L1 UsersLite (zéro allocation de chaînes/maps)
	if !skipL1Lite && redis.UsersLite != nil && redis.UsersLite.IsReady() {
		if n == 1 {
			if userIDs[0] > 0 {
				if raw, err := redis.UsersLite.GetRawStringInt64(ctx, userIDs[0]); err == nil {
					if u, ok := DecodeUserTrustAndGradeRaw(raw, userIDs[0]); ok {
						results[0] = u
						okFlags[0] = true
						return results, okFlags
					}
				}
			}
		} else if raws, found, err := redis.UsersLite.MGetInt64Strings(ctx, userIDs); err == nil {
			for i, uid := range userIDs {
				if !found[i] {
					continue
				}
				if u, ok := DecodeUserTrustAndGradeRaw(raws[i], uid); ok {
					results[i] = u
					okFlags[i] = true
				}
			}
		}
	}

	var missedIDs []int64
	var seenMissed map[int64]struct{}
	for i, uid := range userIDs {
		if !okFlags[i] && uid > 0 {
			if n == 1 {
				missedIDs = []int64{uid}
				break
			}
			if seenMissed == nil {
				seenMissed = make(map[int64]struct{}, n-i)
			}
			if _, dup := seenMissed[uid]; !dup {
				seenMissed[uid] = struct{}{}
				missedIDs = append(missedIDs, uid)
			}
		}
	}
	if len(missedIDs) == 0 {
		return results, okFlags
	}

	// 2. L1 UsersAuth (Tier 1 Core HA)
	if redis.UsersAuth != nil && redis.UsersAuth.IsReady() {
		if len(missedIDs) == 1 {
			uid := missedIDs[0]
			if raw, err := redis.UsersAuth.GetRawStringInt64(ctx, uid); err == nil {
				if u, ok := DecodeUserTrustAndGradeRaw(raw, uid); ok && u.ID != 0 {
					for i, id := range userIDs {
						if !okFlags[i] && id == uid {
							results[i] = u
							okFlags[i] = true
						}
					}
					return results, okFlags
				}
			}
		} else if raws, found, err := redis.UsersAuth.MGetInt64Strings(ctx, missedIDs); err == nil {
			byID := make(map[int64]UserTrustAndGrade, len(missedIDs))
			for i, uid := range missedIDs {
				if !found[i] {
					continue
				}
				if u, ok := DecodeUserTrustAndGradeRaw(raws[i], uid); ok && u.ID != 0 {
					byID[uid] = u
				}
			}
			if len(byID) > 0 {
				for i, uid := range userIDs {
					if !okFlags[i] {
						if u, ok := byID[uid]; ok {
							results[i] = u
							okFlags[i] = true
						}
					}
				}
				remaining := missedIDs[:0]
				for _, uid := range missedIDs {
					if _, ok := byID[uid]; !ok {
						remaining = append(remaining, uid)
					}
				}
				missedIDs = remaining
				if len(missedIDs) == 0 {
					return results, okFlags
				}
			}
		}
	}

	// 3. L2 MongoDB (projection 4 champs uniquement)
	if mongoDocs, errMongo := mongo.MongoLoadUsersTrustAndGradeByIDs(ctx, missedIDs); errMongo == nil && len(mongoDocs) > 0 {
		for i, uid := range userIDs {
			if !okFlags[i] {
				if d, ok := mongoDocs[uid]; ok {
					results[i] = UserTrustAndGrade{
						ID:         d.ID,
						TrustScore: d.TrustScore,
						Grade:      d.Grade,
						Banned:     d.Banned,
					}
					okFlags[i] = true
				}
			}
		}
		remaining := missedIDs[:0]
		for _, uid := range missedIDs {
			if _, ok := mongoDocs[uid]; !ok {
				remaining = append(remaining, uid)
			}
		}
		missedIDs = remaining
		if len(missedIDs) == 0 {
			return results, okFlags
		}
	}

	// 4. L3 PostgreSQL (requête minimale 4 colonnes)
	if pgRows, errPg := postgres.FuncLoadUsersTrustAndGradeByIDs(ctx, missedIDs); errPg == nil && len(pgRows) > 0 {
		for i, uid := range userIDs {
			if !okFlags[i] {
				if r, ok := pgRows[uid]; ok {
					results[i] = UserTrustAndGrade{
						ID:         r.ID,
						TrustScore: r.TrustScore,
						Grade:      r.Grade,
						Banned:     r.Banned,
					}
					okFlags[i] = true
				}
			}
		}
	}

	return results, okFlags
}
