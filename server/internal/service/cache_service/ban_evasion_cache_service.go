package cache_service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// AddBannedEmailHash ajoute en O(1) le hash HMAC d'un email banni dans le Set Redis L1.
func AddBannedEmailHash(ctx context.Context, emailHash string) error {
	h := strings.TrimSpace(emailHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetEmail, h)
}

// AddBannedPhoneHash ajoute en O(1) le hash HMAC d'un téléphone banni dans le Set Redis L1.
func AddBannedPhoneHash(ctx context.Context, phoneHash string) error {
	h := strings.TrimSpace(phoneHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetPhone, h)
}

// AddBannedDeviceHash ajoute en O(1) le hash HMAC d'un identifiant d'appareil banni dans le Set Redis L1.
func AddBannedDeviceHash(ctx context.Context, deviceType, deviceHash string) error {
	h := strings.TrimSpace(deviceHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, deviceSetKey(deviceType), h)
}

// AddBannedCertificationHash ajoute en O(1) le hash HMAC d'une certification officielle bannie dans le Set Redis L1.
func AddBannedCertificationHash(ctx context.Context, certHash string) error {
	h := strings.TrimSpace(certHash)
	if h == "" || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetCert, h)
}

// RemoveBannedDeviceHashes retire de L1 Redis les appareils bannis purgés par le job RGPD.
func RemoveBannedDeviceHashes(ctx context.Context, refs []postgres.BannedDeviceRef) error {
	if len(refs) == 0 || redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return nil
	}
	grouped := make(map[string][]any)
	for _, r := range refs {
		if strings.TrimSpace(r.DeviceHash) == "" {
			continue
		}
		k := deviceSetKey(r.DeviceType)
		grouped[k] = append(grouped[k], r.DeviceHash)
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
		if strings.TrimSpace(h) != "" {
			members = append(members, h)
		}
	}
	if len(members) == 0 {
		return nil
	}
	return redis.BanEvasionIdentityBlacklist.SRem(ctx, variables.BanEvasionSetCert, members...)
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
			checks = append(checks, redis.SetMemberCheck{Key: variables.BanEvasionSetEmail, Member: e})
			signals = append(signals, "email_hash")
		}
		if p != "" {
			checks = append(checks, redis.SetMemberCheck{Key: variables.BanEvasionSetPhone, Member: p})
			signals = append(signals, "phone_hash")
		}
		if d != "" {
			checks = append(checks, redis.SetMemberCheck{Key: deviceSetKey(deviceType), Member: d})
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

	if pgInfra.ReadDB() != nil {
		nowMs := domain.NowMillis()
		if e != "" || p != "" {
			banned, errPg := postgres.FuncIsIdentityBanned(ctx, e, p, nowMs)
			if errPg != nil {
				numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("ban_evasion_identity_l3_check_failed")
			} else if banned {
				return "identity_hash", true
			}
		}
		if d != "" {
			banned, errPg := postgres.FuncIsDeviceBanned(ctx, d, deviceType, nowMs)
			if errPg != nil {
				numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Str("device_type", deviceType).Msg("ban_evasion_device_l3_check_failed")
			} else if banned {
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
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetEmail, h)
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
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetPhone, h)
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
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, setKey, h)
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
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetCert, h)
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
// et retourne le nombre total d'inscriptions observées sur ce bucket pendant `window`.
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

	if err := redis.SignupRiskVelocity.ZRemRangeByScore(ctx, cleanBucket, "-inf", fmt.Sprintf("%d", cutoffMs)); err != nil {
		return 0, err
	}
	if err := redis.SignupRiskVelocity.ZAdd(ctx, cleanBucket, float64(nowMs), member); err != nil {
		return 0, err
	}
	_ = redis.SignupRiskVelocity.Expire(ctx, cleanBucket, window+5*time.Minute)
	return redis.SignupRiskVelocity.ZCard(ctx, cleanBucket)
}

func deviceSetKey(deviceType string) string {
	switch strings.TrimSpace(deviceType) {
	case variables.BannedDeviceTypeHardware:
		return variables.BanEvasionSetHardware
	default:
		return variables.BanEvasionSetDevice
	}
}
