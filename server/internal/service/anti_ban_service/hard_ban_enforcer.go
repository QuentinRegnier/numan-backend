package anti_ban_service

import (
	"context"
	"fmt"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/attestation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// HardBanEnforcementReport résume les empreintes enregistrées lors d'un Hard Ban.
type HardBanEnforcementReport struct {
	EmailHash              string
	PhoneHash              string
	BannedDeviceCount      int
	BannedCertCount        int
	DeviceCheckMarkedCount int
	ExpiresAtMs            int64
}

// EnforceAntiEvasionOnHardBan persiste l'ensemble des empreintes anti-réinscription lors d'un Hard Ban :
//   - email_hash, phone_hash, expires_at dans moderation.stegano_bans (L3) et Sets O(1) Redis (L1)
//   - firebase_installation_id et hardware_id_hash dans moderation.banned_devices (L3) et Sets O(1) Redis (L1)
//   - bit persistant Apple DeviceCheck (si jeton présent dans la session)
//   - hashes HMAC des certifications officielles dans moderation.banned_certifications (L3) et Set O(1) Redis (L1)
//   - marquage temporaire du sous-réseau (/24 ou /48) comme signal faible de corrélation (sans blocage IP sec).
func EnforceAntiEvasionOnHardBan(
	ctx context.Context,
	userID int64,
	steganoID string,
	reason string,
	sourcePostID int64,
	sessions []auth_models.SessionsPayload,
) HardBanEnforcementReport {
	nowMs := domain.NowMillis()
	var expiresAtMs int64
	if variables.SteganoBanRetention > 0 {
		expiresAtMs = nowMs + variables.SteganoBanRetention.Milliseconds()
	}
	report := HardBanEnforcementReport{ExpiresAtMs: expiresAtMs}

	// 1. Chargement du profil utilisateur (Cascade L2 Mongo -> L3 Postgres) pour extraire email, téléphone et certifications.
	userPayload := loadUserBestEffort(ctx, userID)
	if userPayload.Email != "" {
		report.EmailHash = security.HashCanonicalEmail(userPayload.Email)
	}
	if userPayload.Phone != "" {
		report.PhoneHash = security.HashPhoneE164(userPayload.Phone)
	}

	// 2. Persistance dans moderation.stegano_bans (L3) + Sets Redis O(1) (L1)
	if redis.SteganoBanlist != nil && redis.SteganoBanlist.IsReady() {
		if errSAdd := redis.SteganoBanlist.SAdd(ctx, "global", fmt.Sprintf("%d", userID)); errSAdd != nil {
			numan_log.Warn(ctx).Err(errSAdd).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("hard_ban_stegano_cache_register_failed")
		}
	}
	if pgInfra.WriteDB() != nil {
		if errPG := postgres.FuncRegisterSteganoBan(ctx, userID, steganoID, reason, sourcePostID, report.EmailHash, report.PhoneHash, expiresAtMs); errPG != nil {
			numan_log.Warn(ctx).Err(errPG).Dep(numan_log.DepPostgres).TargetUserID(userID).Msg("hard_ban_stegano_postgres_register_failed")
		}
	}

	if report.EmailHash != "" {
		if err := cache_service.AddBannedEmailHash(ctx, report.EmailHash); err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("hard_ban_email_blacklist_l1_failed")
		}
	}
	if report.PhoneHash != "" {
		if err := cache_service.AddBannedPhoneHash(ctx, report.PhoneHash); err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("hard_ban_phone_blacklist_l1_failed")
		}
	}

	// 3. Blacklist des appareils issus des sessions révoquées + marquage Apple DeviceCheck + signal faible sous-réseau
	seenDevices := make(map[string]struct{})
	seenSubnets := make(map[string]struct{})
	for _, sess := range sessions {
		if fbHash := security.HashDeviceToken(sess.FirebaseInstallationID); fbHash != "" {
			if _, dup := seenDevices[fbHash]; !dup {
				seenDevices[fbHash] = struct{}{}
				report.BannedDeviceCount++
				if err := cache_service.AddBannedDeviceHash(ctx, variables.BannedDeviceTypeFirebase, fbHash); err != nil {
					numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("hard_ban_device_l1_failed")
				}
				if pgInfra.WriteDB() != nil {
					if err := postgres.FuncRegisterBannedDevice(ctx, fbHash, variables.BannedDeviceTypeFirebase, userID, reason, expiresAtMs); err != nil {
						numan_log.Warn(ctx).Err(err).Dep(numan_log.DepPostgres).TargetUserID(userID).Msg("hard_ban_device_l3_failed")
					}
				}
			}
		}

		// Empreinte matérielle additionnelle (Android hardware_id_hash)
		if hwRaw := extractDeviceInfoString(sess.DeviceInfo, "hardware_id_hash"); hwRaw != "" {
			hwHash := security.HashDeviceToken(hwRaw)
			if err := cache_service.AddBannedDeviceHash(ctx, variables.BannedDeviceTypeHardware, hwHash); err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("hard_ban_hardware_l1_failed")
			}
			if pgInfra.WriteDB() != nil {
				if err := postgres.FuncRegisterBannedDevice(ctx, hwHash, variables.BannedDeviceTypeHardware, userID, reason, expiresAtMs); err != nil {
					numan_log.Warn(ctx).Err(err).Dep(numan_log.DepPostgres).TargetUserID(userID).Msg("hard_ban_hardware_l3_failed")
				}
			}
		}

		// Marquage persistant côté Apple DeviceCheck si un jeton est disponible sur la session
		if dcTok := extractDeviceInfoString(sess.DeviceInfo, "device_check_token"); dcTok != "" {
			if errDC := attestation_service.MarkIOSDeviceBanned(ctx, dcTok); errDC != nil {
				numan_log.Warn(ctx).Err(errDC).TargetUserID(userID).Msg("hard_ban_apple_devicecheck_mark_failed")
			} else {
				report.DeviceCheckMarkedCount++
			}
		}

		// Signal faible temporaire par sous-réseau (/24 IPv4 ou /48 IPv6) — jamais bloquant seul
		for _, ip := range sess.IPHistory {
			subnet := ExtractSubnetPrefix(ip)
			if subnet == "" {
				continue
			}
			if _, ok := seenSubnets[subnet]; !ok {
				seenSubnets[subnet] = struct{}{}
				if errSub := cache_service.MarkRecentBanSubnet(ctx, subnet, variables.RecentBanSubnetTTL); errSub != nil {
					numan_log.Warn(ctx).Err(errSub).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("hard_ban_recent_subnet_mark_failed")
				}
			}
		}
	}

	// 4. Blacklist des certifications officielles validées du compte banni (Lot 3.1)
	for badgeKey, meta := range userPayload.Badges {
		certHash := strings.TrimSpace(meta.CertHash)
		if certHash == "" {
			continue
		}
		provider := strings.TrimPrefix(badgeKey, "certification_")
		report.BannedCertCount++
		if err := cache_service.AddBannedCertificationHash(ctx, certHash); err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("hard_ban_cert_l1_failed")
		}
		if pgInfra.WriteDB() != nil {
			if err := postgres.FuncRegisterBannedCertification(ctx, certHash, userID, provider, reason, expiresAtMs); err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepPostgres).TargetUserID(userID).Msg("hard_ban_cert_l3_failed")
			}
		}
	}

	return report
}

func loadUserBestEffort(ctx context.Context, userID int64) auth_models.UserPayload {
	if userID <= 0 {
		return auth_models.UserPayload{}
	}
	if u, err := mongo.MongoLoadUser(ctx, userID, "", "", ""); err == nil && u.ID > 0 {
		return u
	}
	if pgInfra.ReadDB() != nil {
		if u, err := postgres.FuncLoadUser(ctx, userID, "", "", ""); err == nil && u.ID > 0 {
			return u
		}
	}
	return auth_models.UserPayload{}
}

func extractDeviceInfoString(info map[string]any, key string) string {
	if info == nil {
		return ""
	}
	raw, ok := info[key]
	if !ok || raw == nil {
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}
