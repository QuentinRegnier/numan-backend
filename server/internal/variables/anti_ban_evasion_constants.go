package variables

import "time"

// ============================================================================
// CONSTANTES & PARAMÈTRES ANTI BAN-EVASION (LOTS 1, 2 & 3)
// ============================================================================

const (
	// Clés de sous-ensembles Redis dans redis.BanEvasionIdentityBlacklist
	BanEvasionSetEmail        = "email"
	BanEvasionSetPhone        = "phone"
	BanEvasionSetDevice       = "device"
	BanEvasionSetHardware     = "hardware"
	BanEvasionSetCert         = "cert"
	BanEvasionSetRecentSubnet = "recent_ban_subnet"

	// Types d'identifiants d'appareils persistés dans moderation.banned_devices
	BannedDeviceTypeFirebase = "firebase_installation_id"
	BannedDeviceTypeHardware = "hardware_id_hash"

	// Plateformes supportées pour l'attestation matérielle à l'inscription
	PlatformIOS     = "ios"
	PlatformAndroid = "android"
	PlatformWeb     = "web"
)

// Paramètres runtime configurables (valeurs sûres par défaut pour local/CI,
// activables strictement en production).
var (
	// --- Lot 2 : Attestation matérielle mobile (iOS App Attest / DeviceCheck & Android Play Integrity) ---
	AttestationEnforcementEnabled          = false
	AttestationRequireIOSAppAttest         = true
	AttestationRequireIOSDeviceCheck       = true
	AttestationRequireAndroidPlayIntegrity = true
	AttestationAndroidRequireStrong        = false
	AttestationRequireWebTurnstile         = true
	AttestationHTTPTimeout                 = 3 * time.Second

	// --- Lot 3 : Scoring réseau/comportemental & Quarantaine silencieuse ---
	TrustScoreSilentQuarantine         = 0.10 // Strictement < TrustThresholdStandard (0.40) pour activer force_quarantine
	SignupRiskQuarantineThreshold      = 60   // Score >= 60 => quarantaine silencieuse + alerte modération
	SignupVelocityWindow               = 1 * time.Hour
	SignupVelocitySubnetThreshold      = 5
	SignupVelocityUAHashThreshold      = 5
	RecentBanSubnetTTL                 = 24 * time.Hour
	BannedMediaPDQHammingThreshold     = 31 // Distance de Hamming PDQ <= 31 (correspondance perceptuelle forte)
	BannedMediaPDQScanMaxPages         = 20
	BannedMediaPDQScanPageSize         = 500
	SignupRiskScoreSubnetVelocity      = 30
	SignupRiskScoreUAHashVelocity      = 25
	SignupRiskScoreRecentBanSubnet     = 35
	SignupRiskScoreSuspiciousDevice    = 25
	SignupRiskScoreMissingAttestation  = 15
	SignupRiskScoreWebNoHardwareAttest = 20
)
