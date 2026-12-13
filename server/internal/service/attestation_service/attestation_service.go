package attestation_service

import (
	"context"
	"strings"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// Service orchestre la vérification d'attestation matérielle iOS (App Attest + DeviceCheck)
// et Android (Play Integrity + hash matériel) avec dépendances injectables.
type Service struct {
	AppAttest     AppleAppAttestVerifier
	DeviceCheck   AppleDeviceCheckClient
	PlayIntegrity GooglePlayIntegrityVerifier
	WebTurnstile  WebTurnstileVerifier
}

var (
	defaultMu       sync.RWMutex
	defaultProvider Provider
)

// NewService construit un service d'attestation avec des vérificateurs injectés.
func NewService(appAttest AppleAppAttestVerifier, deviceCheck AppleDeviceCheckClient, playIntegrity GooglePlayIntegrityVerifier) *Service {
	return &Service{
		AppAttest:     appAttest,
		DeviceCheck:   deviceCheck,
		PlayIntegrity: playIntegrity,
	}
}

// DefaultProvider retourne le fournisseur d'attestation actif (initialisé paresseusement depuis l'environnement).
func DefaultProvider() Provider {
	defaultMu.RLock()
	p := defaultProvider
	defaultMu.RUnlock()
	if p != nil {
		return p
	}
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultProvider == nil {
		defaultProvider = NewService(
			&DefaultAppleAppAttestVerifier{},
			NewHTTPAppleDeviceCheckClientFromEnv(),
			NewHTTPGooglePlayIntegrityVerifierFromEnv(),
		)
		if svc, ok := defaultProvider.(*Service); ok {
			svc.WebTurnstile = NewHTTPCloudflareTurnstileVerifierFromEnv()
		}
	}
	return defaultProvider
}

// SetDefaultProvider remplace le fournisseur global (injection propre pour les tests unitaires sans appel réseau).
func SetDefaultProvider(p Provider) (restore func()) {
	defaultMu.Lock()
	prev := defaultProvider
	defaultProvider = p
	defaultMu.Unlock()
	return func() {
		defaultMu.Lock()
		defaultProvider = prev
		defaultMu.Unlock()
	}
}

// VerifySignupAttestation délègue au fournisseur global actif.
func VerifySignupAttestation(ctx context.Context, req AttestationRequest) (AttestationResult, error) {
	return DefaultProvider().VerifySignupAttestation(ctx, req)
}

// MarkIOSDeviceBanned délègue au fournisseur global actif.
func MarkIOSDeviceBanned(ctx context.Context, deviceCheckToken string) error {
	return DefaultProvider().MarkIOSDeviceBanned(ctx, deviceCheckToken)
}

// VerifySignupAttestation vérifie les preuves matérielles mobiles et la blacklist matériel.
func (s *Service) VerifySignupAttestation(ctx context.Context, req AttestationRequest) (AttestationResult, error) {
	platform := strings.ToLower(strings.TrimSpace(req.Platform))
	res := AttestationResult{
		Platform: platform,
		Enforced: variables.AttestationEnforcementEnabled,
	}

	// 1. Si un identifiant matériel est fourni, vérifie toujours la blacklist matérielle (L1 -> L3)
	if hw := strings.TrimSpace(req.HardwareIDHash); hw != "" {
		hwHash := security.HashDeviceToken(hw)
		res.HardwareHash = hwHash
		if cache_service.IsDeviceHashBannedCascade(ctx, variables.BannedDeviceTypeHardware, hwHash) {
			res.DeviceBanned = true
			res.Reason = "hardware_id_blacklisted"
			numan_log.Warn(ctx).Str("platform", platform).Msg("signup_hardware_id_blacklisted")
			return res, numan_error.NewForbidden(numan_error.CodeUserBanned, "L'inscription n'est pas autorisée depuis cet appareil.", nil)
		}
	}

	hasAnyToken := strings.TrimSpace(req.AppAttestToken) != "" ||
		strings.TrimSpace(req.DeviceCheckToken) != "" ||
		strings.TrimSpace(req.PlayIntegrityToken) != "" ||
		strings.TrimSpace(req.WebTurnstileToken) != ""

	// 2. Si l'enforcement est désactivé (local/CI) et qu'aucun jeton n'est transmis, laisse passer sans bloquer.
	if !variables.AttestationEnforcementEnabled && !hasAnyToken {
		res.Reason = "attestation_disabled"
		return res, nil
	}

	switch platform {
	case variables.PlatformIOS:
		return s.verifyIOS(ctx, req, res)
	case variables.PlatformAndroid:
		return s.verifyAndroid(ctx, req, res)
	case variables.PlatformWeb:
		return s.verifyWeb(ctx, req, res)
	case "":
		if variables.AttestationEnforcementEnabled {
			return res, numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "La plateforme client est requise pour l'attestation.", nil)
		}
		res.Reason = "attestation_disabled"
		return res, nil
	default:
		return res, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Plateforme d'attestation non supportée.", nil)
	}
}

func (s *Service) verifyIOS(ctx context.Context, req AttestationRequest, res AttestationResult) (AttestationResult, error) {
	// A. Apple App Attest (intégrité binaire & appareil)
	needAppAttest := (variables.AttestationEnforcementEnabled && variables.AttestationRequireIOSAppAttest) || strings.TrimSpace(req.AppAttestToken) != ""
	if needAppAttest {
		if s.AppAttest == nil {
			return res, numan_error.NewAppError(503, numan_error.CodeServiceUnavailable, "Vérificateur App Attest indisponible.", nil)
		}
		if err := s.AppAttest.VerifyAttestation(ctx, req.AppAttestKeyID, req.AppAttestToken, req.FirebaseInstallationID); err != nil {
			numan_log.Warn(ctx).Err(err).Str("platform", variables.PlatformIOS).Msg("signup_ios_app_attest_failed")
			return res, err
		}
	}

	// B. Apple DeviceCheck (lecture du bit persistant de Hard Ban côté Apple)
	needDeviceCheck := (variables.AttestationEnforcementEnabled && variables.AttestationRequireIOSDeviceCheck) || strings.TrimSpace(req.DeviceCheckToken) != ""
	if needDeviceCheck {
		if s.DeviceCheck == nil {
			return res, numan_error.NewAppError(503, numan_error.CodeServiceUnavailable, "Client Apple DeviceCheck indisponible.", nil)
		}
		banned, err := s.DeviceCheck.QueryBannedBit(ctx, req.DeviceCheckToken)
		if err != nil {
			numan_log.Warn(ctx).Err(err).Str("platform", variables.PlatformIOS).Msg("signup_ios_devicecheck_error")
			return res, err
		}
		if banned {
			res.DeviceBanned = true
			res.Reason = "apple_devicecheck_banned_bit"
			numan_log.Warn(ctx).Str("platform", variables.PlatformIOS).Msg("signup_ios_devicecheck_banned")
			return res, numan_error.NewForbidden(numan_error.CodeUserBanned, "L'inscription n'est pas autorisée depuis cet appareil.", nil)
		}
	}

	res.Verified = true
	res.IntegrityVerdict = "IOS_ATTESTED"
	return res, nil
}

func (s *Service) verifyAndroid(ctx context.Context, req AttestationRequest, res AttestationResult) (AttestationResult, error) {
	needPlayIntegrity := (variables.AttestationEnforcementEnabled && variables.AttestationRequireAndroidPlayIntegrity) || strings.TrimSpace(req.PlayIntegrityToken) != ""
	if !needPlayIntegrity {
		return res, nil
	}
	if s.PlayIntegrity == nil {
		return res, numan_error.NewAppError(503, numan_error.CodeServiceUnavailable, "Vérificateur Google Play Integrity indisponible.", nil)
	}
	verdict, err := s.PlayIntegrity.VerifyIntegrity(ctx, req.PlayIntegrityToken)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Str("platform", variables.PlatformAndroid).Msg("signup_android_play_integrity_error")
		return res, err
	}
	if variables.AttestationAndroidRequireStrong {
		if !verdict.MeetsStrongIntegrity() {
			res.Reason = "android_strong_integrity_required"
			numan_log.Warn(ctx).Str("platform", variables.PlatformAndroid).Msg("signup_android_strong_integrity_failed")
			return res, numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "L'intégrité matérielle forte de l'appareil Android est requise.", nil)
		}
		res.IntegrityVerdict = "MEETS_STRONG_INTEGRITY"
	} else {
		if !verdict.MeetsDeviceIntegrity() {
			res.Reason = "android_device_integrity_failed"
			numan_log.Warn(ctx).Str("platform", variables.PlatformAndroid).Msg("signup_android_device_integrity_failed")
			return res, numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "L'intégrité de l'appareil Android n'a pas pu être confirmée.", nil)
		}
		if verdict.MeetsStrongIntegrity() {
			res.IntegrityVerdict = "MEETS_STRONG_INTEGRITY"
		} else {
			res.IntegrityVerdict = "MEETS_DEVICE_INTEGRITY"
		}
	}

	res.Verified = true
	return res, nil
}

func (s *Service) verifyWeb(ctx context.Context, req AttestationRequest, res AttestationResult) (AttestationResult, error) {
	tok := strings.TrimSpace(req.WebTurnstileToken)
	if tok == "" {
		tok = strings.TrimSpace(req.AppAttestToken)
	}
	needTurnstile := (variables.AttestationEnforcementEnabled && variables.AttestationRequireWebTurnstile) || tok != ""
	if !needTurnstile {
		res.Reason = "web_turnstile_optional"
		return res, nil
	}
	if s.WebTurnstile == nil {
		return res, numan_error.NewAppError(503, numan_error.CodeServiceUnavailable, "Vérificateur Cloudflare Turnstile indisponible.", nil)
	}
	if err := s.WebTurnstile.VerifyToken(ctx, tok, req.RemoteIP); err != nil {
		numan_log.Warn(ctx).Err(err).Str("platform", variables.PlatformWeb).Msg("signup_web_turnstile_failed")
		return res, err
	}
	res.Verified = true
	res.IntegrityVerdict = "WEB_TURNSTILE_VERIFIED"
	return res, nil
}

// MarkIOSDeviceBanned positionne le bit persistant de Hard Ban sur Apple DeviceCheck.
func (s *Service) MarkIOSDeviceBanned(ctx context.Context, deviceCheckToken string) error {
	if strings.TrimSpace(deviceCheckToken) == "" || s.DeviceCheck == nil {
		return nil
	}
	return s.DeviceCheck.MarkDeviceBanned(ctx, deviceCheckToken)
}
