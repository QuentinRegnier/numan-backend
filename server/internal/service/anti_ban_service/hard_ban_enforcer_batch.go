package anti_ban_service

import (
	"context"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/attestation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// AntiEvasionPGDevice représente une empreinte d'appareil à persister dans moderation.banned_devices (L3).
type AntiEvasionPGDevice struct {
	DeviceHash string
	DeviceType string
}

// AntiEvasionPGCert représente un hash de certification officielle à persister dans moderation.banned_certifications (L3).
type AntiEvasionPGCert struct {
	CertHash string
	Provider string
}

// AntiEvasionExecutionPlan regroupe le calcul CPU des empreintes anti-évasion afin que l'appelant puisse :
//  1. fusionner toutes les écritures L1 Redis (SteganoBanlist, BanEvasionIdentityBlacklist, RecentSubnets) dans son pipeline unique,
//  2. exécuter en parallèle la persistance L3 PostgreSQL + marquage Apple DeviceCheck.
type AntiEvasionExecutionPlan struct {
	UserID            int64
	SteganoID         string
	Reason            string
	SourcePostID      int64
	Report            HardBanEnforcementReport
	BanSetAdds        []redis.AuditBanSetAdd
	RecentSubnets     []redis.AuditRecentSubnetWrite
	PGDevices         []AntiEvasionPGDevice
	PGCerts           []AntiEvasionPGCert
	DeviceCheckTokens []string
}

// PrepareAntiEvasionEnforcement prépare en mémoire (0 appel réseau) l'ensemble des empreintes anti-réinscription
// à partir d'un UserPayload déjà chargé et des sessions révoquées.
func PrepareAntiEvasionEnforcement(
	userID int64,
	userPayload auth_models.UserPayload,
	steganoID string,
	reason string,
	sourcePostID int64,
	sessions []auth_models.SessionsPayload,
) AntiEvasionExecutionPlan {
	nowMs := domain.NowMillis()
	var expiresAtMs int64
	if variables.SteganoBanRetention > 0 {
		expiresAtMs = nowMs + variables.SteganoBanRetention.Milliseconds()
	}

	plan := AntiEvasionExecutionPlan{
		UserID:       userID,
		SteganoID:    steganoID,
		Reason:       reason,
		SourcePostID: sourcePostID,
		Report:       HardBanEnforcementReport{ExpiresAtMs: expiresAtMs},
	}

	if userPayload.Email != "" {
		if h := strings.TrimSpace(security.HashCanonicalEmail(userPayload.Email)); h != "" {
			plan.Report.EmailHash = h
			plan.BanSetAdds = append(plan.BanSetAdds, redis.AuditBanSetAdd{
				SetKey: variables.BanEvasionSetEmail,
				Member: h,
			})
		}
	}
	if userPayload.Phone != "" {
		if h := strings.TrimSpace(security.HashPhoneE164(userPayload.Phone)); h != "" {
			plan.Report.PhoneHash = h
			plan.BanSetAdds = append(plan.BanSetAdds, redis.AuditBanSetAdd{
				SetKey: variables.BanEvasionSetPhone,
				Member: h,
			})
		}
	}

	if len(sessions) > 0 {
		seenDevices := make(map[string]struct{}, len(sessions))
		seenSubnets := make(map[string]struct{}, len(sessions))
		subnetTTL := variables.RecentBanSubnetTTL

		for _, sess := range sessions {
			if fbHash := strings.TrimSpace(security.HashDeviceToken(sess.FirebaseInstallationID)); fbHash != "" {
				if _, dup := seenDevices[fbHash]; !dup {
					seenDevices[fbHash] = struct{}{}
					plan.Report.BannedDeviceCount++
					plan.BanSetAdds = append(plan.BanSetAdds, redis.AuditBanSetAdd{
						SetKey: variables.BanEvasionSetDevice,
						Member: fbHash,
					})
					plan.PGDevices = append(plan.PGDevices, AntiEvasionPGDevice{
						DeviceHash: fbHash,
						DeviceType: variables.BannedDeviceTypeFirebase,
					})
				}
			}

			if hwRaw := extractDeviceInfoString(sess.DeviceInfo, "hardware_id_hash"); hwRaw != "" {
				if hwHash := strings.TrimSpace(security.HashDeviceToken(hwRaw)); hwHash != "" {
					plan.BanSetAdds = append(plan.BanSetAdds, redis.AuditBanSetAdd{
						SetKey: variables.BanEvasionSetHardware,
						Member: hwHash,
					})
					plan.PGDevices = append(plan.PGDevices, AntiEvasionPGDevice{
						DeviceHash: hwHash,
						DeviceType: variables.BannedDeviceTypeHardware,
					})
				}
			}

			if dcTok := extractDeviceInfoString(sess.DeviceInfo, "device_check_token"); dcTok != "" {
				plan.DeviceCheckTokens = append(plan.DeviceCheckTokens, dcTok)
			}

			for _, ip := range sess.IPHistory {
				subnet := strings.TrimSpace(ExtractSubnetPrefix(ip))
				if subnet == "" {
					continue
				}
				if _, ok := seenSubnets[subnet]; !ok {
					seenSubnets[subnet] = struct{}{}
					plan.RecentSubnets = append(plan.RecentSubnets, redis.AuditRecentSubnetWrite{
						Key: variables.BanEvasionSetRecentSubnet + ":" + subnet,
						TTL: subnetTTL,
					})
				}
			}
		}
	}

	for badgeKey, meta := range userPayload.Badges {
		certHash := strings.TrimSpace(meta.CertHash)
		if certHash == "" {
			continue
		}
		provider := strings.TrimPrefix(badgeKey, "certification_")
		plan.Report.BannedCertCount++
		plan.BanSetAdds = append(plan.BanSetAdds, redis.AuditBanSetAdd{
			SetKey: variables.BanEvasionSetCert,
			Member: certHash,
		})
		plan.PGCerts = append(plan.PGCerts, AntiEvasionPGCert{
			CertHash: certHash,
			Provider: provider,
		})
	}

	return plan
}

// PersistAntiEvasionL3AndAttestation exécute les écritures L3 PostgreSQL (stegano_bans, banned_devices,
// banned_certifications) et le marquage Apple DeviceCheck préparés par PrepareAntiEvasionEnforcement.
func PersistAntiEvasionL3AndAttestation(ctx context.Context, plan *AntiEvasionExecutionPlan) {
	if plan == nil {
		return
	}
	if pgInfra.WriteDB() != nil {
		if errPG := postgres.FuncRegisterSteganoBan(
			ctx,
			plan.UserID,
			plan.SteganoID,
			plan.Reason,
			plan.SourcePostID,
			plan.Report.EmailHash,
			plan.Report.PhoneHash,
			plan.Report.ExpiresAtMs,
		); errPG != nil {
			numan_log.Warn(ctx).Err(errPG).Dep(numan_log.DepPostgres).TargetUserID(plan.UserID).Msg("hard_ban_stegano_postgres_register_failed")
		}

		for _, dev := range plan.PGDevices {
			if err := postgres.FuncRegisterBannedDevice(ctx, dev.DeviceHash, dev.DeviceType, plan.UserID, plan.Reason, plan.Report.ExpiresAtMs); err != nil {
				msg := "hard_ban_device_l3_failed"
				if dev.DeviceType == variables.BannedDeviceTypeHardware {
					msg = "hard_ban_hardware_l3_failed"
				}
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepPostgres).TargetUserID(plan.UserID).Msg(msg)
			}
		}

		for _, cert := range plan.PGCerts {
			if err := postgres.FuncRegisterBannedCertification(ctx, cert.CertHash, plan.UserID, cert.Provider, plan.Reason, plan.Report.ExpiresAtMs); err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepPostgres).TargetUserID(plan.UserID).Msg("hard_ban_cert_l3_failed")
			}
		}
	}

	for _, dcTok := range plan.DeviceCheckTokens {
		if errDC := attestation_service.MarkIOSDeviceBanned(ctx, dcTok); errDC != nil {
			numan_log.Warn(ctx).Err(errDC).TargetUserID(plan.UserID).Msg("hard_ban_apple_devicecheck_mark_failed")
		} else {
			plan.Report.DeviceCheckMarkedCount++
		}
	}
}
