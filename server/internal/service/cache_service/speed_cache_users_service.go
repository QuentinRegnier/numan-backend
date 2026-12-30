package cache_service

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

const maxPooledUserLiteBatchCap = 128 * 1024

var userLiteBatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

// ############################################################################
// # SERVICE : SPEED CACHE (PROFILS UTILISATEURS ALLÉGÉS)
// ############################################################################

// storeUserLiteInSpeedCache sauvegarde directement un objet UserLiteRequest
// et met à jour l'index Lexicographique pour la recherche et l'autocomplétion.
func storeUserLiteInSpeedCache(ctx context.Context, userLitePayload lite_models.UserLiteRequest) error {

	// 1. Insertion dans l'index lexicographique ("pseudo:id")
	lexicographicValue := strings.ToLower(userLitePayload.Username) + ":" + strconv.FormatInt(userLitePayload.ID, 10)
	errLex := redis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, lexicographicValue)
	if errLex != nil {
		numan_log.Warn(ctx).Err(errLex).Dep(numan_log.DepRedis).TargetUserID(userLitePayload.ID).Msg("user_lex_index_update_failed")
	}

	// 2. Sauvegarde dans l'Object Cache Rapide L1
	errSet := redis.UsersLite.SetObject(ctx, userLitePayload.ID, userLitePayload)
	if errSet != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder l'utilisateur dans le cache.",
			errSet,
		)
	}

	return nil
}

// UpdateUserLiteInSpeedCache met à jour le profil UserLite dans le SPEED cache L1.
func UpdateUserLiteInSpeedCache(ctx context.Context, userLitePayload lite_models.UserLiteRequest) error {
	// Error already wrapped by storeUserLiteInSpeedCache; propagate it without wrapping again.
	return storeUserLiteInSpeedCache(ctx, userLitePayload)
}

// AddUserToSpeedCache insère un nouvel utilisateur (à la création de compte) dans
// l'index de recherche et le store SPEED cache L1.
func AddUserToSpeedCache(ctx context.Context, userPayload auth_models.UserPayload, settingsPayload user_settings_models.UserSettingsPayload) error {
	return writeUserToSpeedCache(ctx, userPayload, settingsPayload, true, true)
}

// UpdateUserProfileInSpeedCache rafraîchit le profil Lite dans le SPEED cache L1
// et ne met à jour l'index lexicographique que lorsque le username a changé.
func UpdateUserProfileInSpeedCache(ctx context.Context, userPayload auth_models.UserPayload, settingsPayload user_settings_models.UserSettingsPayload, usernameChanged bool) error {
	return writeUserToSpeedCache(ctx, userPayload, settingsPayload, usernameChanged, false)
}

func writeUserToSpeedCache(ctx context.Context, userPayload auth_models.UserPayload, settingsPayload user_settings_models.UserSettingsPayload, updateLex bool, updateLang bool) error {
	if updateLex {
		lexicographicValue := strings.ToLower(userPayload.Username) + ":" + strconv.FormatInt(userPayload.ID, 10)
		if errLex := redis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, lexicographicValue); errLex != nil {
			numan_log.Warn(ctx).Err(errLex).Dep(numan_log.DepRedis).TargetUserID(userPayload.ID).Msg("user_lex_index_update_failed")
		}
	}

	userBadges := userPayload.Badges
	if userBadges == nil {
		userBadges = lite_models.UserBadges{}
	}

	trustScore := userPayload.TrustScore
	if trustScore == 0 && !userPayload.Banned {
		trustScore = variables.TrustScoreInitial
	}
	constructedUserLite := lite_models.UserLiteRequest{
		ID:                      userPayload.ID,
		Username:                userPayload.Username,
		FirstName:               userPayload.FirstName,
		LastName:                userPayload.LastName,
		ProfilePictureID:        userPayload.ProfilePictureID,
		Bio:                     userPayload.Bio,
		Grade:                   userPayload.Grade,
		TrustScore:              trustScore,
		ModeratorTrustScore:     userPayload.ModeratorTrustScore,
		BlameCount:              userPayload.BlameCount,
		QuarantinePostsApproved: userPayload.QuarantinePostsApproved,
		Badges:                  userBadges,
		ConversationPermission:  settingsPayload.Privacy.ConversationPermission,
		AddGroupPermission:      settingsPayload.Privacy.AddGroupPermission,
		HideConnections:         settingsPayload.Privacy.HideConnections,
		ShowOnlineStatus:        settingsPayload.Privacy.ShowOnlineStatus,
		AllowTagging:            settingsPayload.Privacy.AllowTagging,
		AllowMentions:           settingsPayload.Privacy.AllowMentions,
	}

	errSet := redis.UsersLite.SetObjectInt64(ctx, userPayload.ID, constructedUserLite)
	if errSet != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter l'utilisateur au cache.",
			errSet,
		)
	}

	if updateLang && !userPayload.Banned && !userPayload.Desactivated {
		if errLang := AddUserToLanguageIndex(ctx, userPayload.ID, settingsPayload.DisplayAndContent.Language); errLang != nil {
			numan_log.Warn(ctx).Err(errLang).Dep(numan_log.DepRedis).TargetUserID(userPayload.ID).Msg("user_lang_index_update_failed")
		}
	}

	return nil
}

// UpdateUserSpeedCachePrivacy synchronise les changements de confidentialité directement
// en RAM pour un effet immédiat sur les autres utilisateurs.
func UpdateUserSpeedCachePrivacy(ctx context.Context, userID int64, conversationPerm int, addGroupPerm int, hideConnectionsPerm int) error {
	var userLitePayload lite_models.UserLiteRequest

	errGet := redis.UsersLite.GetObjectInt64(ctx, userID, &userLitePayload)
	if errGet != nil && !numan_error.Is(errGet, redis.ErrNotFound) {
		numan_log.Warn(ctx).Err(errGet).Dep(numan_log.DepRedis).Msg("user_lite_privacy_read_failed")
	}
	if errGet == nil && userLitePayload.ID != 0 {
		if userLitePayload.ConversationPermission == conversationPerm &&
			userLitePayload.AddGroupPermission == addGroupPerm &&
			userLitePayload.HideConnections == hideConnectionsPerm {
			return nil
		}
		userLitePayload.ConversationPermission = conversationPerm
		userLitePayload.AddGroupPermission = addGroupPerm
		userLitePayload.HideConnections = hideConnectionsPerm

		errSet := redis.UsersLite.SetObjectInt64(ctx, userID, userLitePayload)
		if errSet != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de mettre à jour la confidentialité de l'utilisateur dans le cache.",
				errSet,
			)
		}
	}
	return nil
}

// SearchUserByPrefix recherche des utilisateurs via l'autocomplétion.
func SearchUserByPrefix(ctx context.Context, searchPrefix string, searchOffset, searchLimit int64) ([]lite_models.UserLiteRequest, error) {

	// 1. Recherche ultra-rapide dans l'index lexicographique
	lexicographicResultsList, errLex := redis.UsersLex.ZRangeByLex(ctx, variables.LexicographicGlobalKey, strings.ToLower(searchPrefix), searchOffset, searchLimit)
	if errLex != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de rechercher les utilisateurs dans le cache.",
			errLex,
		)
	}

	if len(lexicographicResultsList) == 0 {
		return []lite_models.UserLiteRequest{}, nil
	}

	// 2. Extraction des IDs
	extractedIDsList := make([]int64, 0, len(lexicographicResultsList))
	for _, lexString := range lexicographicResultsList {
		// Le format stocké est "pseudo:id"
		if _, idPart, ok := strings.Cut(lexString, ":"); ok && strings.IndexByte(idPart, ':') < 0 {
			if parsedID := pkg.ParseInt64(idPart); parsedID != 0 {
				extractedIDsList = append(extractedIDsList, parsedID)
			}
		}
	}

	if len(extractedIDsList) == 0 {
		return []lite_models.UserLiteRequest{}, nil
	}

	// 3. Hydratation massive via MGET sans allocation de map sur la collection UsersLite
	raws, found, errMGet := redis.UsersLite.MGetInt64Strings(ctx, extractedIDsList)
	if errMGet != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'hydrater les utilisateurs depuis le cache.",
			errMGet,
		)
	}

	hydratedUsersList := make([]lite_models.UserLiteRequest, 0, len(extractedIDsList))

	// 4. On boucle sur l'array originel pour conserver l'ordre alphabétique
	for i, requestedID := range extractedIDsList {
		if found[i] {
			var userLitePayload lite_models.UserLiteRequest
			if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &userLitePayload); errUnmarshal == nil {
				hydratedUsersList = append(hydratedUsersList, userLitePayload)
			} else {
				numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).TargetUserID(requestedID).Msg("user_lite_unmarshal_failed")
			}
		}
	}

	// Si un ID manque dans le cache, on l'ignore silencieusement.
	// Pour de l'autocomplétion, la vitesse prime sur l'exhaustivité absolue.
	return hydratedUsersList, nil
}

// GetUsernamesSlice récupère uniquement les usernames d'un lot d'utilisateurs
// (L1 UsersLite -> L1 UsersAuth -> L2 projection {id, username} -> L3 SQL minimal),
// sans charger UserSettings ni réhydrater les index lexicographiques/linguistiques.
func GetUsernamesSlice(ctx context.Context, userIDs []int64) []string {
	n := len(userIDs)
	if n == 0 {
		return nil
	}
	names := make([]string, n)

	// 1. L1 UsersLite MGET
	if redis.UsersLite != nil {
		if raws, found, err := redis.UsersLite.MGetInt64Strings(ctx, userIDs); err == nil {
			for i := range userIDs {
				if !found[i] {
					continue
				}
				var u lite_models.UserLiteRequest
				if errUn := redis.UnmarshalMsgPackString(raws[i], &u); errUn == nil && u.Username != "" {
					names[i] = u.Username
				}
			}
		}
	}

	var missedIDs []int64
	for i, uid := range userIDs {
		if names[i] == "" && uid > 0 {
			missedIDs = append(missedIDs, uid)
		}
	}
	if len(missedIDs) == 0 {
		return names
	}

	// 2. L1 UsersAuth MGET (si disponible)
	if redis.UsersAuth != nil && redis.UsersAuth.IsReady() {
		if raws, found, err := redis.UsersAuth.MGetInt64Strings(ctx, missedIDs); err == nil {
			byID := make(map[int64]string, len(missedIDs))
			for i, uid := range missedIDs {
				if !found[i] {
					continue
				}
				var u auth_models.UserPayload
				if errUn := redis.UnmarshalMsgPackString(raws[i], &u); errUn == nil && u.Username != "" {
					byID[uid] = u.Username
				}
			}
			if len(byID) > 0 {
				var stillMissed []int64
				for i, uid := range userIDs {
					if names[i] == "" {
						if un, ok := byID[uid]; ok {
							names[i] = un
						} else if uid > 0 {
							stillMissed = append(stillMissed, uid)
						}
					}
				}
				missedIDs = stillMissed
				if len(missedIDs) == 0 {
					return names
				}
			}
		}
	}

	// 3. L2 MongoDB projection {id, username}
	if mongoNames, errMongo := mongo.MongoLoadUsernamesByIDs(ctx, missedIDs); errMongo == nil && len(mongoNames) > 0 {
		var stillMissed []int64
		for i, uid := range userIDs {
			if names[i] == "" {
				if un, ok := mongoNames[uid]; ok {
					names[i] = un
				} else if uid > 0 {
					stillMissed = append(stillMissed, uid)
				}
			}
		}
		missedIDs = stillMissed
		if len(missedIDs) == 0 {
			return names
		}
	}

	// 4. L3 PostgreSQL requête minimale SELECT id, username
	if pgNames, errPg := postgres.FuncLoadUsernamesByIDs(ctx, missedIDs); errPg == nil && len(pgNames) > 0 {
		for i, uid := range userIDs {
			if names[i] == "" {
				if un, ok := pgNames[uid]; ok {
					names[i] = un
				}
			}
		}
	}

	return names
}

// UserIdentity représente l'identité publique minimale (ID, Username, ProfilePictureID)
// utilisée par les routes de lecture de contenu (posts, commentaires, messages) sans charger UserSettings.
type UserIdentity struct {
	ID               int64
	Username         string
	ProfilePictureID int64
}

// GetUsersIdentitySlice récupère uniquement (ID, Username, ProfilePictureID) pour un lot d'utilisateurs
// (L1 UsersLite -> L1 UsersAuth -> L2 projection minimale -> L3 SQL 3 colonnes),
// sans charger UserSettings, PasswordHash ni réhydrater UsersAuth/UserSettings/UsersLex/UsersLang.
func GetUsersIdentitySlice(ctx context.Context, userIDs []int64) ([]UserIdentity, []bool) {
	n := len(userIDs)
	if n == 0 {
		return nil, nil
	}
	identities := make([]UserIdentity, n)
	okFlags := make([]bool, n)

	// 1. L1 UsersLite MGET packé (décodage binaire zéro-réflexion 3 champs uniquement, sans allouer Bio/FirstName/LastName/Badges)
	if redis.UsersLite != nil {
		_ = redis.UsersLite.MGetInt64Packed(ctx, userIDs, func(i int, raw string, found bool) {
			if !found {
				return
			}
			var fast redis.UserIdentityFast
			if errUn := redis.DecodeUserIdentityFast(raw, &fast); errUn == nil && (fast.ID > 0 || fast.Username != "") {
				id := fast.ID
				if id == 0 {
					id = userIDs[i]
				}
				identities[i] = UserIdentity{ID: id, Username: fast.Username, ProfilePictureID: fast.ProfilePictureID}
				okFlags[i] = true
			}
		})
	}

	var missedIDs []int64
	var seenMissed map[int64]struct{}
	for i, uid := range userIDs {
		if !okFlags[i] && uid > 0 {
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
		return identities, okFlags
	}

	// 2. L1 UsersAuth MGET packé (extraction directe 3 champs sans décoder PasswordHash/TOTPSecret/Badges)
	if redis.UsersAuth != nil && redis.UsersAuth.IsReady() {
		var byID map[int64]UserIdentity
		_ = redis.UsersAuth.MGetInt64Packed(ctx, missedIDs, func(i int, raw string, found bool) {
			if !found {
				return
			}
			var fast redis.UserIdentityFast
			if errUn := redis.DecodeUserIdentityFast(raw, &fast); errUn == nil && fast.ID != 0 {
				if byID == nil {
					byID = make(map[int64]UserIdentity, len(missedIDs))
				}
				byID[missedIDs[i]] = UserIdentity{ID: fast.ID, Username: fast.Username, ProfilePictureID: fast.ProfilePictureID}
			}
		})
		if len(byID) > 0 {
			for i, uid := range userIDs {
				if !okFlags[i] {
					if idObj, ok := byID[uid]; ok {
						identities[i] = idObj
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
				return identities, okFlags
			}
		}
	}

	// 3. L2 MongoDB projection {id, username, profile_picture_id}
	if mongoIdentities, errMongo := mongo.MongoLoadUserIdentitiesByIDs(ctx, missedIDs); errMongo == nil && len(mongoIdentities) > 0 {
		for i, uid := range userIDs {
			if !okFlags[i] {
				if d, ok := mongoIdentities[uid]; ok {
					identities[i] = UserIdentity{ID: d.ID, Username: d.Username, ProfilePictureID: d.ProfilePictureID}
					okFlags[i] = true
				}
			}
		}
		remaining := missedIDs[:0]
		for _, uid := range missedIDs {
			if _, ok := mongoIdentities[uid]; !ok {
				remaining = append(remaining, uid)
			}
		}
		missedIDs = remaining
		if len(missedIDs) == 0 {
			return identities, okFlags
		}
	}

	// 4. L3 PostgreSQL requête minimale 3 colonnes
	if pgIdentities, errPg := postgres.FuncLoadUserIdentitiesByIDs(ctx, missedIDs); errPg == nil && len(pgIdentities) > 0 {
		for i, uid := range userIDs {
			if !okFlags[i] {
				if r, ok := pgIdentities[uid]; ok {
					identities[i] = UserIdentity{ID: r.ID, Username: r.Username, ProfilePictureID: r.ProfilePictureID}
					okFlags[i] = true
				}
			}
		}
	}

	return identities, okFlags
}

// GetUsersLiteSlice récupère un lot d'empreintes minimales utilisateurs depuis le SPEED Cache (L1) en 1 RTT
// sans allocation de map, avec fallback batché léger L2 (projections MongoDB $in) / L3 (1 seul LEFT JOIN SQL)
// uniquement pour les entrées absentes.
func GetUsersLiteSlice(ctx context.Context, userIDs []int64) ([]lite_models.UserLiteRequest, []bool) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	users := make([]lite_models.UserLiteRequest, len(userIDs))
	okFlags := make([]bool, len(userIDs))

	_ = redis.UsersLite.MGetInt64Packed(ctx, userIDs, func(i int, raw string, found bool) {
		if found {
			if errUnmarshal := redis.UnmarshalMsgPackString(raw, &users[i]); errUnmarshal == nil {
				okFlags[i] = true
			}
		}
	})

	var firstIdxByID map[int64]int
	var dupIdxByID map[int64][]int
	var uniqueMissedIDs []int64
	for i, uid := range userIDs {
		if !okFlags[i] && uid > 0 {
			if firstIdxByID == nil {
				firstIdxByID = make(map[int64]int, len(userIDs)-i)
				uniqueMissedIDs = make([]int64, 0, len(userIDs)-i)
			}
			if _, seen := firstIdxByID[uid]; !seen {
				firstIdxByID[uid] = i
				uniqueMissedIDs = append(uniqueMissedIDs, uid)
			} else {
				if dupIdxByID == nil {
					dupIdxByID = make(map[int64][]int, 4)
				}
				dupIdxByID[uid] = append(dupIdxByID[uid], i)
			}
		}
	}
	if len(uniqueMissedIDs) == 0 {
		return users, okFlags
	}

	// Fast-path 1 seul miss : fallback direct sans allocation batch.
	if len(uniqueMissedIDs) == 1 {
		uid := uniqueMissedIDs[0]
		if u, err := getUserLiteSkipL1(ctx, uid); err == nil {
			idx := firstIdxByID[uid]
			users[idx] = u
			okFlags[idx] = true
			for _, di := range dupIdxByID[uid] {
				users[di] = u
				okFlags[di] = true
			}
		}
		return users, okFlags
	}

	l1Items := make([]lite_models.UserLiteRequest, 0, len(uniqueMissedIDs))
	var langBatch map[int64][]int64

	recordResolved := func(lite lite_models.UserLiteRequest, banned, desactivated bool, lang int) {
		idx, ok := firstIdxByID[lite.ID]
		if !ok || okFlags[idx] {
			return
		}
		users[idx] = lite
		okFlags[idx] = true
		if dups := dupIdxByID[lite.ID]; len(dups) > 0 {
			for _, di := range dups {
				users[di] = lite
				okFlags[di] = true
			}
		}
		l1Items = append(l1Items, lite)
		if !banned && !desactivated && lang > 0 {
			if langBatch == nil {
				langBatch = make(map[int64][]int64, 4)
			}
			langKey := int64(lang)
			langBatch[langKey] = append(langBatch[langKey], lite.ID)
		}
	}

	// ── ÉTAPE 2 : FALLBACK L2 LÉGER (PROJECTIONS MONGODB $in EN PARALLÈLE) ──
	var (
		mongoUsers    []mongo.UserLiteRawDoc
		errMongoUsers error
		mongoSettings []mongo.UserLiteSettingsDoc
		wgMongo       sync.WaitGroup
	)
	if mongo.Users != nil && mongo.Users.DB != nil {
		wgMongo.Add(1)
		go func() {
			defer wgMongo.Done()
			mongoUsers, errMongoUsers = mongo.MongoLoadUsersLiteByIDs(ctx, uniqueMissedIDs)
		}()
		if mongo.UserSettings != nil && mongo.UserSettings.DB != nil {
			wgMongo.Add(1)
			go func() {
				defer wgMongo.Done()
				mongoSettings, _ = mongo.MongoLoadUserLiteSettingsByUserIDs(ctx, uniqueMissedIDs)
			}()
		}
		wgMongo.Wait()

		if errMongoUsers == nil && len(mongoUsers) > 0 {
			settingsByUID := make(map[int64]mongo.UserLiteSettingsDoc, len(mongoSettings))
			for _, s := range mongoSettings {
				settingsByUID[s.UserID] = s
			}
			for _, u := range mongoUsers {
				if u.ID == 0 {
					continue
				}
				badges := u.Badges
				if badges == nil {
					badges = lite_models.UserBadges{}
				}
				trustScore := u.TrustScore
				if trustScore == 0 && !u.Banned {
					trustScore = variables.TrustScoreInitial
				}
				s := settingsByUID[u.ID]
				lite := lite_models.UserLiteRequest{
					ID:                      u.ID,
					Username:                u.Username,
					FirstName:               u.FirstName,
					LastName:                u.LastName,
					ProfilePictureID:        u.ProfilePictureID,
					Bio:                     u.Bio,
					Grade:                   u.Grade,
					TrustScore:              trustScore,
					ModeratorTrustScore:     u.ModeratorTrustScore,
					BlameCount:              u.BlameCount,
					QuarantinePostsApproved: u.QuarantinePostsApproved,
					Badges:                  badges,
					ConversationPermission:  s.Privacy.ConversationPermission,
					AddGroupPermission:      s.Privacy.AddGroupPermission,
					HideConnections:         s.Privacy.HideConnections,
					ShowOnlineStatus:        s.Privacy.ShowOnlineStatus,
					AllowTagging:            s.Privacy.AllowTagging,
					AllowMentions:           s.Privacy.AllowMentions,
				}
				recordResolved(lite, u.Banned, u.Desactivated, s.DisplayAndContent.Language)
			}
		}
	}

	// ── ÉTAPE 3 : FALLBACK L3 LÉGER (1 SEULE REQUÊTE SQL LEFT JOIN) ─────────
	var pgIDs []int64
	for _, uid := range uniqueMissedIDs {
		if !okFlags[firstIdxByID[uid]] {
			pgIDs = append(pgIDs, uid)
		}
	}
	if len(pgIDs) > 0 {
		if pgRows, errPg := postgres.FuncLoadUsersLiteByIDs(ctx, pgIDs); errPg == nil {
			for _, row := range pgRows {
				if row.Lite.ID == 0 {
					continue
				}
				recordResolved(row.Lite, row.Banned, row.Desactivated, row.Language)
			}
		} else {
			// Fallback ultime de compatibilité pour les fakes unitaires ne supportant pas le LEFT JOIN
			var (
				authUsers    []auth_models.UserPayload
				authFound    []bool
				settingsList []user_settings_models.UserSettingsPayload
				wgFallback   sync.WaitGroup
			)
			wgFallback.Add(2)
			go func() {
				defer wgFallback.Done()
				authUsers, authFound = GetUsersAuthBatch(ctx, pgIDs)
			}()
			go func() {
				defer wgFallback.Done()
				settingsList = object_cache_service.GetUserSettingsBatch(ctx, pgIDs)
			}()
			wgFallback.Wait()

			for j := range pgIDs {
				if !authFound[j] {
					continue
				}
				u := authUsers[j]
				s := settingsList[j]
				badges := u.Badges
				if badges == nil {
					badges = lite_models.UserBadges{}
				}
				trustScore := u.TrustScore
				if trustScore == 0 && !u.Banned {
					trustScore = variables.TrustScoreInitial
				}
				lite := lite_models.UserLiteRequest{
					ID:                      u.ID,
					Username:                u.Username,
					FirstName:               u.FirstName,
					LastName:                u.LastName,
					ProfilePictureID:        u.ProfilePictureID,
					Bio:                     u.Bio,
					Grade:                   u.Grade,
					TrustScore:              trustScore,
					ModeratorTrustScore:     u.ModeratorTrustScore,
					BlameCount:              u.BlameCount,
					QuarantinePostsApproved: u.QuarantinePostsApproved,
					Badges:                  badges,
					ConversationPermission:  s.Privacy.ConversationPermission,
					AddGroupPermission:      s.Privacy.AddGroupPermission,
					HideConnections:         s.Privacy.HideConnections,
					ShowOnlineStatus:        s.Privacy.ShowOnlineStatus,
					AllowTagging:            s.Privacy.AllowTagging,
					AllowMentions:           s.Privacy.AllowMentions,
				}
				recordResolved(lite, u.Banned, u.Desactivated, s.DisplayAndContent.Language)
			}
		}
	}

	if len(l1Items) > 0 {
		go func(items []lite_models.UserLiteRequest, langs map[int64][]int64) {
			bgCtx := numan_log.DetachContext(ctx)
			type sliceSpan struct {
				id    int64
				start int
				end   int
			}
			buf := userLiteBatchBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			enc := msgpack.GetEncoder()
			enc.Reset(buf)
			spans := make([]sliceSpan, 0, len(items))
			totalLexBytes := 0
			for i := range items {
				totalLexBytes += len(items[i].Username) + 21
				start := buf.Len()
				if err := enc.Encode(&items[i]); err != nil {
					buf.Truncate(start)
					numan_log.Warn(bgCtx).Err(err).Dep(numan_log.DepRedis).TargetUserID(items[i].ID).Msg("user_lite_batch_marshal_failed")
					continue
				}
				spans = append(spans, sliceSpan{id: items[i].ID, start: start, end: buf.Len()})
			}
			msgpack.PutEncoder(enc)
			if len(spans) > 0 {
				rawSlab := buf.Bytes()
				encoded := make([]redis.EncodedInt64Item, len(spans))
				for i, sp := range spans {
					encoded[i] = redis.EncodedInt64Item{ID: sp.id, Data: rawSlab[sp.start:sp.end]}
				}
				if errSet := redis.UsersLite.SetManyRaw(bgCtx, encoded); errSet != nil {
					numan_log.Warn(bgCtx).Err(errSet).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("user_lite_batch_l1_rehydration_failed")
				}
			}
			if buf.Cap() <= maxPooledUserLiteBatchCap {
				userLiteBatchBufPool.Put(buf)
			}
			lexSlab := make([]byte, 0, totalLexBytes)
			lexEnds := make([]int, len(items))
			for i := range items {
				un := items[i].Username
				hasNonASCII := false
				for j := 0; j < len(un); j++ {
					if un[j] >= 0x80 {
						hasNonASCII = true
						break
					}
				}
				if !hasNonASCII {
					for j := 0; j < len(un); j++ {
						c := un[j]
						if c >= 'A' && c <= 'Z' {
							c += 'a' - 'A'
						}
						lexSlab = append(lexSlab, c)
					}
				} else {
					lexSlab = append(lexSlab, strings.ToLower(un)...)
				}
				lexSlab = append(lexSlab, ':')
				lexSlab = strconv.AppendInt(lexSlab, items[i].ID, 10)
				lexEnds[i] = len(lexSlab)
			}
			if len(lexSlab) > 0 {
				lexStr := unsafe.String(unsafe.SliceData(lexSlab), len(lexSlab))
				lexes := make([]string, len(items))
				prev := 0
				for i, end := range lexEnds {
					lexes[i] = lexStr[prev:end]
					prev = end
				}
				if errLex := redis.UsersLex.ZAddManyMembers(bgCtx, variables.LexicographicGlobalKey, 0, lexes); errLex != nil {
					numan_log.Warn(bgCtx).Err(errLex).Dep(numan_log.DepRedis).Msg("user_lex_index_batch_update_failed")
				}
			}
			if len(langs) > 0 && redis.UsersLang != nil {
				if errLang := redis.UsersLang.SAddBatch(bgCtx, langs); errLang != nil {
					numan_log.Warn(bgCtx).Err(errLang).Dep(numan_log.DepRedis).Msg("user_lang_index_batch_update_failed")
				}
			}
		}(l1Items, langBatch)
	}

	return users, okFlags
}

// GetUserLite récupère l'empreinte minimale d'un utilisateur depuis le SPEED Cache (L1)
// avec un fallback en cascade L2 (MongoDB) -> L3 (PostgreSQL) et réhydratation automatique.
func GetUserLite(ctx context.Context, userID int64) (lite_models.UserLiteRequest, error) {
	var userLitePayload lite_models.UserLiteRequest

	// ── ÉTAPE 1 : TENTATIVE L1 (SPEED CACHE) ────────────────────────────────
	errL1 := redis.UsersLite.GetObjectInt64(ctx, userID, &userLitePayload)
	if errL1 == nil {
		return userLitePayload, nil
	}

	return getUserLiteSkipL1(ctx, userID)
}

func getUserLiteSkipL1(ctx context.Context, userID int64) (lite_models.UserLiteRequest, error) {
	var userLitePayload lite_models.UserLiteRequest

	// ── ÉTAPE 2 : FALLBACK CASCADE L1 (UsersAuth) -> L2 (Mongo) -> L3 (PG) ──
	userPayload, errUser := GetUserAuthCascade(ctx, userID)
	if errUser != nil {
		// Error already wrapped by GetUserAuthCascade; propagate it without wrapping again.
		return userLitePayload, errUser
	}

	settingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, userID)
	if errSettings != nil {
		numan_log.Warn(ctx).Err(errSettings).TargetUserID(userID).Msg("user_lite_settings_load_failed")
	}
	if errAdd := AddUserToSpeedCache(ctx, userPayload, settingsPayload); errAdd != nil {
		numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("user_lite_l1_rehydration_failed")
	}

	userBadges := userPayload.Badges
	if userBadges == nil {
		userBadges = lite_models.UserBadges{}
	}

	return lite_models.UserLiteRequest{
		ID:                     userPayload.ID,
		Username:               userPayload.Username,
		FirstName:              userPayload.FirstName,
		LastName:               userPayload.LastName,
		ProfilePictureID:       userPayload.ProfilePictureID,
		Bio:                    userPayload.Bio,
		Grade:                  userPayload.Grade,
		TrustScore:             userPayload.TrustScore,
		Badges:                 userBadges,
		ConversationPermission: settingsPayload.Privacy.ConversationPermission,
		AddGroupPermission:     settingsPayload.Privacy.AddGroupPermission,
		HideConnections:        settingsPayload.Privacy.HideConnections,
		ShowOnlineStatus:       settingsPayload.Privacy.ShowOnlineStatus,
		AllowTagging:           settingsPayload.Privacy.AllowTagging,
		AllowMentions:          settingsPayload.Privacy.AllowMentions,
	}, nil
}
