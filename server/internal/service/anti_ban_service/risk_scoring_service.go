package anti_ban_service

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/attestation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// SignupRiskAssessment synthétise le score de risque réseau/comportemental d'une inscription.
// Un score >= SignupRiskQuarantineThreshold déclenche une quarantaine silencieuse sans indice à l'attaquant.
type SignupRiskAssessment struct {
	RiskScore              int
	ShouldSilentQuarantine bool
	Signals                []string
	SubnetPrefix           string
}

// ExtractSubnetPrefix réduit une IP brute en préfixe sous-réseau (/24 pour IPv4, /48 pour IPv6).
// Ne sert jamais de critère de blocage sec, uniquement de signal faible de corrélation/vélocité.
func ExtractSubnetPrefix(rawIP string) string {
	clean := compliance_models.NormalizeClientIP(rawIP)
	if clean == "" {
		return ""
	}
	addr, err := netip.ParseAddr(clean)
	if err != nil {
		return ""
	}
	addr = addr.Unmap()
	bits := 24
	if addr.Is6() {
		bits = 48
	}
	prefix, err := addr.Prefix(bits)
	if err != nil {
		return ""
	}
	return prefix.String()
}

// EvaluateSignupRisk agrège les signaux faibles réseau, appareil et comportementaux pour détecter
// une tentative probable de contournement de Hard Ban sans jamais bloquer uniquement sur l'adresse IP.
func EvaluateSignupRisk(
	ctx context.Context,
	candidateUserID int64,
	ipAddress string,
	input auth_models.SignUpInput,
	attRes attestation_service.AttestationResult,
) SignupRiskAssessment {
	meta := compliance_models.ClientMetaFromContext(ctx)
	effectiveIP := meta.IP
	if effectiveIP == "" {
		effectiveIP = compliance_models.NormalizeClientIP(ipAddress)
	}
	res, _ := EvaluateSignupRiskStrict(
		ctx,
		candidateUserID,
		effectiveIP,
		meta.UserAgentHash,
		input.Platform,
		input.HardwareIDHash,
		input.DeviceInfo,
		attRes.Verified,
	)
	return res
}

// EvaluateSignupRiskStrict exécute l'évaluation complète anti-ban-evasion (NL-6) en distinguant
// explicitement une erreur technique transitoire (ex: Redis Core indisponible/timeout -> erreur non-nulle,
// le worker passe la ligne en état `failed` retryable) d'une décision métier (`approved` / `rejected`).
// Une erreur technique n'est JAMAIS interprétée comme une validation.
func EvaluateSignupRiskStrict(
	ctx context.Context,
	candidateUserID int64,
	ipAddress string,
	userAgentHash string,
	platformRaw string,
	hardwareIDHash string,
	deviceInfo map[string]any,
	attVerified bool,
) (SignupRiskAssessment, error) {
	effectiveIP := compliance_models.NormalizeClientIP(ipAddress)
	subnet := ExtractSubnetPrefix(effectiveIP)
	assessment := SignupRiskAssessment{
		SubnetPrefix: subnet,
	}

	var memberBuf [48]byte
	b := strconv.AppendInt(memberBuf[:0], candidateUserID, 10)
	b = append(b, ':')
	b = strconv.AppendInt(b, domain.NowMillis(), 10)
	memberID := string(b)

	// Signaux 1, 2 & 3 en 1 seul pipeline Redis Core (vélocité sous-réseau + ban récent sous-réseau + vélocité UA)
	if subnet != "" || userAgentHash != "" {
		riskRedis := cache_service.EvaluateSignupRiskRedis(ctx, subnet, userAgentHash, memberID, variables.SignupVelocityWindow)

		if subnet != "" {
			if riskRedis.SubnetErr != nil {
				numan_log.Warn(ctx).Err(riskRedis.SubnetErr).Dep(numan_log.DepRedis).Msg("signup_risk_subnet_velocity_failed")
				return assessment, fmt.Errorf("signup risk subnet velocity redis error: %w", riskRedis.SubnetErr)
			}
			if riskRedis.SubnetCount >= int64(variables.SignupVelocitySubnetThreshold) {
				assessment.RiskScore += variables.SignupRiskScoreSubnetVelocity
				assessment.Signals = append(assessment.Signals, "high_subnet_velocity")
			}

			// Signal 2 : Corrélation avec un Hard Ban récent sur le même sous-réseau (signal faible uniquement)
			if riskRedis.RecentBanSubnet {
				assessment.RiskScore += variables.SignupRiskScoreRecentBanSubnet
				assessment.Signals = append(assessment.Signals, "recent_hard_ban_same_subnet")
			}
		}

		// Signal 3 : Vélocité d'inscription par UserAgentHash (ClientMetaMiddleware)
		if userAgentHash != "" {
			if riskRedis.UAErr != nil {
				numan_log.Warn(ctx).Err(riskRedis.UAErr).Dep(numan_log.DepRedis).Msg("signup_risk_ua_velocity_failed")
				return assessment, fmt.Errorf("signup risk ua velocity redis error: %w", riskRedis.UAErr)
			}
			if riskRedis.UACount >= int64(variables.SignupVelocityUAHashThreshold) {
				assessment.RiskScore += variables.SignupRiskScoreUAHashVelocity
				assessment.Signals = append(assessment.Signals, "high_ua_velocity")
			}
		}
	}

	// Signal 4 : Marqueurs d'environnement suspect dans DeviceInfo (émulateur, root, jailbreak)
	if hasSuspiciousDeviceMarkers(deviceInfo) {
		assessment.RiskScore += variables.SignupRiskScoreSuspiciousDevice
		assessment.Signals = append(assessment.Signals, "suspicious_device_environment")
	}

	// Signal 5 : Absence d'attestation sur plateforme mobile déclarée (en mode observation)
	// ou inscription Web dépourvue d'identifiant matériel persistant (signal faible non bloquant seul)
	platform := strings.ToLower(strings.TrimSpace(platformRaw))
	if (platform == variables.PlatformIOS || platform == variables.PlatformAndroid) && !attVerified {
		assessment.RiskScore += variables.SignupRiskScoreMissingAttestation
		assessment.Signals = append(assessment.Signals, "unverified_mobile_attestation")
	} else if platform == variables.PlatformWeb && strings.TrimSpace(hardwareIDHash) == "" {
		assessment.RiskScore += variables.SignupRiskScoreWebNoHardwareAttest
		assessment.Signals = append(assessment.Signals, "web_ephemeral_device_id")
	}

	if assessment.RiskScore >= variables.SignupRiskQuarantineThreshold {
		assessment.ShouldSilentQuarantine = true
	}

	return assessment, nil
}

// RaiseModerationEvasionAlert crée un ticket prioritaire dans la file d'administration
// lorsqu'une quarantaine silencieuse ou un ré-upload média suspect est déclenché.
func RaiseModerationEvasionAlert(ctx context.Context, userID int64, riskScore int, signals []string, detail string) int64 {
	if userID <= 0 {
		return 0
	}
	reportID := pkg.SafeGenerateID()
	nowMs := domain.NowMillis()
	note := fmt.Sprintf("ban_evasion_alert(score=%d, signals=%s): %s", riskScore, strings.Join(signals, ","), strings.TrimSpace(detail))
	if len(note) > 480 {
		note = note[:480]
	}

	ticket := &moderation_models.ModerationTicketRecord{
		ReportID:        reportID,
		TargetType:      variables.ReportTargetUser,
		TargetID:        userID,
		TargetOwnerID:   userID,
		Category:        variables.ReportCatIdentityTheft,
		ReportOrigin:    variables.ReportOriginSystem,
		State:           variables.ReportStatePending,
		Reason:          note,
		PriorityScore:   float64(riskScore),
		CGUFeedbackNote: note,
		CreatedAt:       nowMs,
		UpdatedAt:       nowMs,
	}

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		numan_log.Warn(ctx).Err(errSave).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("ban_evasion_alert_ticket_save_failed")
		return 0
	}
	if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueAdmin, reportID, float64(riskScore)); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).ReportID(reportID).Msg("ban_evasion_alert_queue_index_failed")
	}

	numan_log.Warn(ctx).
		Int64(numan_log.LogKeyUserID, userID).
		ReportID(reportID).
		Int("risk_score", riskScore).
		Str("signals", strings.Join(signals, ",")).
		Msg("ban_evasion_moderation_alert_created")

	return reportID
}

func hasSuspiciousDeviceMarkers(info map[string]any) bool {
	if len(info) == 0 {
		return false
	}
	boolFlags := []string{"is_emulator", "is_rooted", "is_jailbroken", "frida_detected", "hook_detected"}
	for _, k := range boolFlags {
		if v, ok := info[k]; ok {
			if b, isBool := v.(bool); isBool && b {
				return true
			}
		}
	}
	if model, ok := info["model"].(string); ok {
		lower := strings.ToLower(model)
		if strings.Contains(lower, "emulator") || strings.Contains(lower, "simulator") || strings.Contains(lower, "sdk_gphone") {
			return true
		}
	}
	return false
}
