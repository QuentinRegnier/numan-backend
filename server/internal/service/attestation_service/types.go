package attestation_service

import "context"

// AttestationRequest regroupe les preuves d'attestation matérielle fournies lors d'une inscription mobile.
type AttestationRequest struct {
	Platform               string
	AppAttestToken         string
	AppAttestKeyID         string
	DeviceCheckToken       string
	PlayIntegrityToken     string
	WebTurnstileToken      string
	RemoteIP               string
	HardwareIDHash         string
	FirebaseInstallationID string
}

// AttestationResult décrit le résultat vérifié de l'attestation matérielle.
type AttestationResult struct {
	Verified         bool
	Enforced         bool
	Platform         string
	DeviceBanned     bool
	IntegrityVerdict string
	HardwareHash     string
	Reason           string
}

// PlayIntegrityVerdict représente le verdict retourné par l'API Google Play Integrity.
type PlayIntegrityVerdict struct {
	DeviceRecognitionVerdicts []string
	AppRecognitionVerdict     string
	PackageName               string
}

// MeetsDeviceIntegrity indique si l'appareil satisfait au moins MEETS_DEVICE_INTEGRITY ou MEETS_STRONG_INTEGRITY.
func (v PlayIntegrityVerdict) MeetsDeviceIntegrity() bool {
	for _, verdict := range v.DeviceRecognitionVerdicts {
		if verdict == "MEETS_DEVICE_INTEGRITY" || verdict == "MEETS_STRONG_INTEGRITY" {
			return true
		}
	}
	return false
}

// MeetsStrongIntegrity indique si l'appareil satisfait MEETS_STRONG_INTEGRITY (Hardware-backed Keystore).
func (v PlayIntegrityVerdict) MeetsStrongIntegrity() bool {
	for _, verdict := range v.DeviceRecognitionVerdicts {
		if verdict == "MEETS_STRONG_INTEGRITY" {
			return true
		}
	}
	return false
}

// AppleAppAttestVerifier vérifie l'objet d'attestation Apple App Attest (intégrité binaire & appareil iOS).
type AppleAppAttestVerifier interface {
	VerifyAttestation(ctx context.Context, keyID, attestationToken, challenge string) error
}

// AppleDeviceCheckClient lit et écrit les 2 bits persistants côté Apple DeviceCheck.
// bit0 = true signifie que l'appareil physique a été marqué comme banni lors d'un Hard Ban.
type AppleDeviceCheckClient interface {
	QueryBannedBit(ctx context.Context, deviceCheckToken string) (bool, error)
	MarkDeviceBanned(ctx context.Context, deviceCheckToken string) error
}

// GooglePlayIntegrityVerifier décode et valide un jeton Google Play Integrity côté serveur.
type GooglePlayIntegrityVerifier interface {
	VerifyIntegrity(ctx context.Context, integrityToken string) (PlayIntegrityVerdict, error)
}

// WebTurnstileVerifier vérifie un jeton Cloudflare Turnstile côté serveur (/turnstile/v0/siteverify).
type WebTurnstileVerifier interface {
	VerifyToken(ctx context.Context, token, remoteIP string) error
}

// Provider définit le port applicatif DDD de vérification d'attestation matérielle.
type Provider interface {
	VerifySignupAttestation(ctx context.Context, req AttestationRequest) (AttestationResult, error)
	MarkIOSDeviceBanned(ctx context.Context, deviceCheckToken string) error
}
