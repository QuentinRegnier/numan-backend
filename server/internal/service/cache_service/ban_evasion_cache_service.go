package cache_service

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// encodeBlacklistMember compresse un hash SHA-256 hexadécimal (64 caractères) en 32 octets binaires bruts
// afin de diviser par 2 l'empreinte RAM dans les Redis Sets Tier 1 Core (NL-6).
// Les chaînes arbitraires non-hexadécimales 64B sont conservées telles quelles.
func encodeBlacklistMember(raw string) string {
	h := strings.TrimSpace(raw)
	if len(h) == 64 {
		var dst [32]byte
		if n, err := hex.Decode(dst[:], []byte(h)); err == nil && n == 32 {
			return string(dst[:])
		}
	}
	return h
}

// IsBanEvasionBlacklistReady indique si les Redis Sets Tier 1 Core (TTL=0) des blacklists
// anti-réinscription ont été intégralement réchauffés au démarrage depuis PostgreSQL (NL-6).
func IsBanEvasionBlacklistReady(ctx context.Context) bool {
	if redis.SystemReadiness == nil || !redis.SystemReadiness.IsReady() {
		return false
	}
	v, err := redis.SystemReadiness.GetInt64(ctx, variables.BanEvasionBlacklistReadinessKey)
	return err == nil && v == 1
}

// MarkBanEvasionBlacklistReady pose le marqueur autoritaire de complétude après warm-up complet (NL-6).
func MarkBanEvasionBlacklistReady(ctx context.Context) error {
	if redis.SystemReadiness == nil || !redis.SystemReadiness.IsReady() {
		return redis.ErrNotInitialized
	}
	return redis.SystemReadiness.SetPrimitive(ctx, variables.BanEvasionBlacklistReadinessKey, "1")
}

// AddBannedEmailHash ajoute en O(1) le hash HMAC d'un email banni dans le Set Redis L1 (Tier 1 Core, TTL=0).
func AddBannedEmailHash(ctx context.Context, emailHash string) error {
	h := encodeBlacklistMember(emailHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetEmail, h)
}

// AddBannedPhoneHash ajoute en O(1) le hash HMAC d'un téléphone banni dans le Set Redis L1 (Tier 1 Core, TTL=0).
func AddBannedPhoneHash(ctx context.Context, phoneHash string) error {
	h := encodeBlacklistMember(phoneHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetPhone, h)
}

// AddBannedDeviceHash ajoute en O(1) le hash HMAC d'un identifiant d'appareil banni dans le Set Redis L1 (Tier 1 Core, TTL=0).
func AddBannedDeviceHash(ctx context.Context, deviceType, deviceHash string) error {
	h := encodeBlacklistMember(deviceHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, deviceSetKey(deviceType), h)
}

// AddBannedCertificationHash ajoute en O(1) le hash HMAC d'une certification officielle bannie dans le Set Redis L1.
func AddBannedCertificationHash(ctx context.Context, certHash string) error {
	h := encodeBlacklistMember(certHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetCert, h)
}

// RemoveBannedIdentityHashes retire de L1 Redis les hashes email/téléphone purgés par le job RGPD (NL-6).
func RemoveBannedIdentityHashes(ctx context.Context, emailHashes, phoneHashes []string) error {
	if redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	var firstErr error
	if len(emailHashes) > 0 {
		members := make([]any, 0, len(emailHashes))
		for _, h := range emailHashes {
			if m := encodeBlacklistMember(h); m != "" {
				members = append(members, m)
			}
		}
		if len(members) > 0 {
			if err := redis.BanEvasionIdentityBlacklist.SRem(ctx, variables.BanEvasionSetEmail, members...); err != nil {
				firstErr = err
			}
		}
	}
	if len(phoneHashes) > 0 {
		members := make([]any, 0, len(phoneHashes))
		for _, h := range phoneHashes {
			if m := encodeBlacklistMember(h); m != "" {
				members = append(members, m)
			}
		}
		if len(members) > 0 {
			if err := redis.BanEvasionIdentityBlacklist.SRem(ctx, variables.BanEvasionSetPhone, members...); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// RemoveBannedDeviceHashes retire de L1 Redis les appareils bannis purgés par le job RGPD.
func RemoveBannedDeviceHashes(ctx context.Context, refs []postgres.BannedDeviceRef) error {
	if len(refs) == 0 || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	grouped := make(map[string][]any)
	for _, r := range refs {
		m := encodeBlacklistMember(r.DeviceHash)
		if m == "" {
			continue
		}
		k := deviceSetKey(r.DeviceType)
		grouped[k] = append(grouped[k], m)
	}
	var firstErr error
	for k, members := range grouped {
		if err := redis.BanEvasionIdentityBlacklist.SRem(ctx, k, members...); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RemoveBannedCertificationHashes retire de L1 Redis les hashes de certifications purgés par le job RGPD.
func RemoveBannedCertificationHashes(ctx context.Context, hashes []string) error {
	if len(hashes) == 0 || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	members := make([]any, 0, len(hashes))
	for _, h := range hashes {
		if m := encodeBlacklistMember(h); m != "" {
			members = append(members, m)
		}
	}
	if len(members) == 0 {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SRem(ctx, variables.BanEvasionSetCert, members...)
}

// CheckSignupBansAuthoritative exécute le contrôle anti-réinscription fail-closed (NL-6) :
//   - Si le Redis Core (TTL=0) est indisponible -> FAIL-CLOSED (503 Service Unavailable).
//   - Si le marqueur de complétude L1 est actif -> lecture L1-only en 1 pipeline O(1), ZÉRO requête PostgreSQL.
//   - Si le marqueur L1 n'est pas encore posé (cold start / flush) -> fallback PostgreSQL autoritaire ;
//     si PostgreSQL échoue ou est indisponible -> FAIL-CLOSED (503), aucune inscription autorisée.
func CheckSignupBansAuthoritative(ctx context.Context, emailHash, phoneHash, deviceType, deviceHash string) (string, bool, error) {
	eRaw := strings.TrimSpace(emailHash)
	pRaw := strings.TrimSpace(phoneHash)
	dRaw := strings.TrimSpace(deviceHash)
	if eRaw == "" && pRaw == "" && dRaw == "" {
		return "", false, nil
	}

	if redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return "", false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Les vérifications de sécurité à l'inscription sont momentanément indisponibles.",
			numan_error.New("ban evasion L1 blacklist unavailable (fail-closed)"),
		)
	}

	checks := make([]redis.SetMemberCheck, 0, 3)
	signals := make([]string, 0, 3)
	if eRaw != "" {
		checks = append(checks, redis.SetMemberCheck{Key: variables.BanEvasionSetEmail, Member: encodeBlacklistMember(eRaw)})
		signals = append(signals, "email_hash")
	}
	if pRaw != "" {
		checks = append(checks, redis.SetMemberCheck{Key: variables.BanEvasionSetPhone, Member: encodeBlacklistMember(pRaw)})
		signals = append(signals, "phone_hash")
	}
	if dRaw != "" {
		checks = append(checks, redis.SetMemberCheck{Key: deviceSetKey(deviceType), Member: encodeBlacklistMember(dRaw)})
		signals = append(signals, "firebase_installation_id")
	}

	hits, errL1 := redis.BanEvasionIdentityBlacklist.SIsMemberBatch(ctx, checks)
	if errL1 != nil {
		numan_log.Error(ctx).Err(errL1).Dep(numan_log.DepRedis).Msg("ban_evasion_signup_l1_fail_closed")
		return "", false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Les vérifications de sécurité à l'inscription sont momentanément indisponibles.",
			errL1,
		)
	}
	for i, banned := range hits {
		if banned {
			return signals[i], true, nil
		}
	}

	// Si le warm-up complet au démarrage est garanti, L1 Tier 1 Core (TTL=0) fait foi : ZÉRO hit PostgreSQL !
	if IsBanEvasionBlacklistReady(ctx) {
		return "", false, nil
	}

	// L1 pas encore marqué complet : fallback autoritaire PostgreSQL obligatoire (jamais fail-open !)
	if pgInfra.ReadDB() == nil {
		numan_log.Error(ctx).Dep(numan_log.DepPostgres).Msg("ban_evasion_signup_not_ready_and_pg_unavailable_fail_closed")
		return "", false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Les vérifications de sécurité à l'inscription sont momentanément indisponibles.",
			numan_error.New("ban evasion blacklist not seeded and PostgreSQL unavailable (fail-closed)"),
		)
	}

	nowMs := domain.NowMillis()
	identityBanned, deviceBanned, errPg := postgres.FuncCheckSignupBans(ctx, eRaw, pRaw, dRaw, deviceType, nowMs)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).Str("device_type", deviceType).Msg("ban_evasion_signup_l3_fail_closed")
		return "", false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Les vérifications de sécurité à l'inscription sont momentanément indisponibles.",
			errPg,
		)
	}
	if identityBanned {
		return "identity_hash", true, nil
	}
	if deviceBanned {
		if errAdd := AddBannedDeviceHash(ctx, deviceType, dRaw); errAdd != nil {
			numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Str("device_type", deviceType).Msg("ban_evasion_device_l1_rehydrate_failed")
		}
		return "firebase_installation_id", true, nil
	}
	return "", false, nil
}

// CheckSignupBansCascade vérifie en 1 seul pipeline Redis L1 synchrone (puis fallback L3 PostgreSQL)
// si l'email, le téléphone ou l'appareil appartient à un compte hard-banni.
// Retourne le signal déclencheur ("email_hash", "phone_hash", "identity_hash", "firebase_installation_id") et true si banni.
func CheckSignupBansCascade(ctx context.Context, emailHash, phoneHash, deviceType, deviceHash string) (string, bool) {
	e := strings.TrimSpace(emailHash)
	p := strings.TrimSpace(phoneHash)
	d := strings.TrimSpace(deviceHash)

	if redis.BanEvasionIdentityBlacklist != nil && redis.BanEvasionIdentityBlacklist.IsReady() {
		checks := make([]redis.SetMemberCheck, 0, 3)
		signals := make([]string, 0, 3)
		if e != "" {
			checks = append(checks, redis.SetMemberCheck{Key: variables.BanEvasionSetEmail, Member: encodeBlacklistMember(e)})
			signals = append(signals, "email_hash")
		}
		if p != "" {
			checks = append(checks, redis.SetMemberCheck{Key: variables.BanEvasionSetPhone, Member: encodeBlacklistMember(p)})
			signals = append(signals, "phone_hash")
		}
		if d != "" {
			checks = append(checks, redis.SetMemberCheck{Key: deviceSetKey(deviceType), Member: encodeBlacklistMember(d)})
			signals = append(signals, "firebase_installation_id")
		}
		if len(checks) > 0 {
			hits, err := redis.BanEvasionIdentityBlacklist.SIsMemberBatch(ctx, checks)
			if err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("ban_evasion_signup_l1_batch_check_failed")
			} else {
				for i, banned := range hits {
					if banned {
						return signals[i], true
					}
				}
			}
		}
	}

	if pgInfra.ReadDB() != nil && (e != "" || p != "" || d != "") {
		nowMs := domain.NowMillis()
		identityBanned, deviceBanned, errPg := postgres.FuncCheckSignupBans(ctx, e, p, d, deviceType, nowMs)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Str("device_type", deviceType).Msg("ban_evasion_signup_l3_check_failed")
		} else {
			if identityBanned {
				return "identity_hash", true
			}
			if deviceBanned {
				if errAdd := AddBannedDeviceHash(ctx, deviceType, d); errAdd != nil {
					numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Str("device_type", deviceType).Msg("ban_evasion_device_l1_rehydrate_failed")
				}
				return "firebase_installation_id", true
			}
		}
	}

	return "", false
}

// IsEmailHashBannedCascade vérifie en O(1) L1 Redis puis en fallback L3 PostgreSQL (avec réhydratation L1)
// si l'empreinte email appartient à un compte hard-banni.
func IsEmailHashBannedCascade(ctx context.Context, emailHash string) bool {
	h := strings.TrimSpace(emailHash)
	if h == "" {
		return false
	}
	if redis.BanEvasionIdentityBlacklist != nil && redis.BanEvasionIdentityBlacklist.IsReady() {
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetEmail, encodeBlacklistMember(h))
		if err == nil && isMember {
			return true
		}
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("ban_evasion_email_l1_check_failed")
		}
	}
	if pgInfra.ReadDB() != nil {
		banned, errPg := postgres.FuncIsIdentityBanned(ctx, h, "", domain.NowMillis())
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("ban_evasion_email_l3_check_failed")
			return false
		}
		if banned {
			if errAdd := AddBannedEmailHash(ctx, h); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Msg("ban_evasion_email_l1_rehydrate_failed")
			}
			return true
		}
	}
	return false
}

// IsPhoneHashBannedCascade vérifie en O(1) L1 Redis puis en fallback L3 PostgreSQL (avec réhydratation L1)
// si l'empreinte téléphone appartient à un compte hard-banni.
func IsPhoneHashBannedCascade(ctx context.Context, phoneHash string) bool {
	h := strings.TrimSpace(phoneHash)
	if h == "" {
		return false
	}
	if redis.BanEvasionIdentityBlacklist != nil && redis.BanEvasionIdentityBlacklist.IsReady() {
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetPhone, encodeBlacklistMember(h))
		if err == nil && isMember {
			return true
		}
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("ban_evasion_phone_l1_check_failed")
		}
	}
	if pgInfra.ReadDB() != nil {
		banned, errPg := postgres.FuncIsIdentityBanned(ctx, "", h, domain.NowMillis())
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("ban_evasion_phone_l3_check_failed")
			return false
		}
		if banned {
			if errAdd := AddBannedPhoneHash(ctx, h); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Msg("ban_evasion_phone_l1_rehydrate_failed")
			}
			return true
		}
	}
	return false
}

// IsDeviceHashBannedCascade vérifie en O(1) L1 Redis puis en fallback L3 PostgreSQL (avec réhydratation L1)
// si l'empreinte d'appareil (Firebase Installation ID ou hardware ID) est bannie.
func IsDeviceHashBannedCascade(ctx context.Context, deviceType, deviceHash string) bool {
	h := strings.TrimSpace(deviceHash)
	if h == "" {
		return false
	}
	setKey := deviceSetKey(deviceType)
	if redis.BanEvasionIdentityBlacklist != nil && redis.BanEvasionIdentityBlacklist.IsReady() {
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, setKey, encodeBlacklistMember(h))
		if err == nil && isMember {
			return true
		}
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("device_type", deviceType).Msg("ban_evasion_device_l1_check_failed")
		}
	}
	if pgInfra.ReadDB() != nil {
		banned, errPg := postgres.FuncIsDeviceBanned(ctx, h, deviceType, domain.NowMillis())
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Str("device_type", deviceType).Msg("ban_evasion_device_l3_check_failed")
			return false
		}
		if banned {
			if errAdd := AddBannedDeviceHash(ctx, deviceType, h); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Str("device_type", deviceType).Msg("ban_evasion_device_l1_rehydrate_failed")
			}
			return true
		}
	}
	return false
}

// IsCertificationHashBannedCascade vérifie en O(1) L1 Redis puis en fallback L3 PostgreSQL (avec réhydratation L1)
// si l'empreinte HMAC(prestataire, certification_id) est blacklistée suite à un Hard Ban.
func IsCertificationHashBannedCascade(ctx context.Context, certHash string) bool {
	h := strings.TrimSpace(certHash)
	if h == "" {
		return false
	}
	if redis.BanEvasionIdentityBlacklist != nil && redis.BanEvasionIdentityBlacklist.IsReady() {
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetCert, encodeBlacklistMember(h))
		if err == nil && isMember {
			return true
		}
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("ban_evasion_cert_l1_check_failed")
		}
	}
	if pgInfra.ReadDB() != nil {
		banned, errPg := postgres.FuncIsCertificationBanned(ctx, h, domain.NowMillis())
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("ban_evasion_cert_l3_check_failed")
			return false
		}
		if banned {
			if errAdd := AddBannedCertificationHash(ctx, h); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Msg("ban_evasion_cert_l1_rehydrate_failed")
			}
			return true
		}
	}
	return false
}

// MarkRecentBanSubnet enregistre temporairement (TTL 24h) un sous-réseau associé à un Hard Ban récent
// comme signal faible de corrélation (jamais utilisé comme blocage IP sec).
func MarkRecentBanSubnet(ctx context.Context, subnetKey string, ttl time.Duration) error {
	clean := strings.TrimSpace(subnetKey)
	if clean == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	if ttl <= 0 {
		ttl = variables.RecentBanSubnetTTL
	}
	key := fmt.Sprintf("%s:%s", variables.BanEvasionSetRecentSubnet, clean)
	if err := redis.BanEvasionIdentityBlacklist.SetPrimitive(ctx, key, "1"); err != nil {
		return err
	}
	return redis.BanEvasionIdentityBlacklist.Expire(ctx, key, ttl)
}

// HasRecentBanOnSubnet indique si un Hard Ban a été exécuté récemment depuis ce sous-réseau.
func HasRecentBanOnSubnet(ctx context.Context, subnetKey string) bool {
	clean := strings.TrimSpace(subnetKey)
	if clean == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return false
	}
	key := fmt.Sprintf("%s:%s", variables.BanEvasionSetRecentSubnet, clean)
	exists, err := redis.BanEvasionIdentityBlacklist.Exists(ctx, key)
	if err != nil {
		return false
	}
	return exists
}

// RecordAndCountSignupVelocity enregistre une inscription dans une fenêtre glissante ZSET
// et retourne le nombre total d'inscriptions observées sur ce bucket pendant `window` en 1 RTT atomique (Lua).
func RecordAndCountSignupVelocity(ctx context.Context, bucketKey, member string, window time.Duration) (int64, error) {
	cleanBucket := strings.TrimSpace(bucketKey)
	if cleanBucket == "" || redis.SignupRiskVelocity == nil || !redis.SignupRiskVelocity.IsReady() {
		return 0, nil
	}
	if window <= 0 {
		window = variables.SignupVelocityWindow
	}
	nowMs := domain.NowMillis()
	cutoffMs := nowMs - window.Milliseconds()

	return redis.SignupRiskVelocity.ZWindowTrackAndCount(ctx, cleanBucket, cutoffMs, nowMs, member, window+5*time.Minute)
}

// EvaluateSignupRiskRedis exécute en 1 seul pipeline Redis Core les compteurs de vélocité
// (sous-réseau + UserAgentHash optionnel) et la vérification de ban récent sur le sous-réseau.
func EvaluateSignupRiskRedis(ctx context.Context, subnet, userAgentHash, member string, window time.Duration) redis.SignupRiskResult {
	cleanSubnet := strings.TrimSpace(subnet)
	cleanUA := strings.TrimSpace(userAgentHash)
	if cleanSubnet == "" && cleanUA == "" {
		return redis.SignupRiskResult{}
	}
	if redis.SignupRiskVelocity == nil || !redis.SignupRiskVelocity.IsReady() {
		return redis.SignupRiskResult{
			SubnetErr: redis.ErrNotInitialized,
			UAErr:     redis.ErrNotInitialized,
		}
	}
	if window <= 0 {
		window = variables.SignupVelocityWindow
	}
	nowMs := domain.NowMillis()
	cutoffMs := nowMs - window.Milliseconds()

	var subnetBucket, recentSubnetKey, uaBucket string
	if cleanSubnet != "" {
		subnetBucket = "subnet:" + cleanSubnet
		recentSubnetKey = variables.BanEvasionSetRecentSubnet + ":" + cleanSubnet
	}
	if cleanUA != "" {
		uaBucket = "ua:" + cleanUA
	}
	return redis.EvalSignupRiskPipeline(ctx, subnetBucket, uaBucket, recentSubnetKey, member, cutoffMs, nowMs, window+5*time.Minute)
}

func deviceSetKey(deviceType string) string {
	switch strings.TrimSpace(deviceType) {
	case variables.BannedDeviceTypeHardware:
		return variables.BanEvasionSetHardware
	default:
		return variables.BanEvasionSetDevice
	}
}
