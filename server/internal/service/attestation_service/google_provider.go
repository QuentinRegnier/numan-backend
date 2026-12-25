package attestation_service

import (
	"bytes"
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const googlePlayIntegrityBaseURL = "https://playintegrity.googleapis.com"

// HTTPGooglePlayIntegrityVerifier appelle l'API officielle Google Play Integrity
// (`POST /v1/{packageName}:decodeIntegrityToken`) pour valider l'intégrité matérielle Android.
type HTTPGooglePlayIntegrityVerifier struct {
	BaseURL       string
	PackageName   string
	TokenProvider func(ctx context.Context) (string, error)
	HTTPClient    *http.Client
}

// NewHTTPGooglePlayIntegrityVerifierFromEnv initialise le client Play Integrity depuis l'environnement.
func NewHTTPGooglePlayIntegrityVerifierFromEnv() *HTTPGooglePlayIntegrityVerifier {
	baseURL := googlePlayIntegrityBaseURL
	if custom := strings.TrimSpace(os.Getenv("GOOGLE_PLAY_INTEGRITY_BASE_URL")); custom != "" {
		baseURL = strings.TrimRight(custom, "/")
	}
	staticToken := strings.TrimSpace(os.Getenv("GOOGLE_PLAY_INTEGRITY_ACCESS_TOKEN"))
	return &HTTPGooglePlayIntegrityVerifier{
		BaseURL:     baseURL,
		PackageName: strings.TrimSpace(os.Getenv("GOOGLE_PLAY_PACKAGE_NAME")),
		TokenProvider: func(_ context.Context) (string, error) {
			if staticToken == "" {
				return "", numan_error.New("missing GOOGLE_PLAY_INTEGRITY_ACCESS_TOKEN")
			}
			return staticToken, nil
		},
		HTTPClient: &http.Client{Timeout: variables.AttestationHTTPTimeout},
	}
}

type decodeIntegrityTokenRequest struct {
	IntegrityToken string `json:"integrityToken"`
}

type decodeIntegrityTokenResponse struct {
	TokenPayloadExternal struct {
		RequestDetails struct {
			RequestPackageName string `json:"requestPackageName"`
		} `json:"requestDetails"`
		AppIntegrity struct {
			AppRecognitionVerdict string `json:"appRecognitionVerdict"`
		} `json:"appIntegrity"`
		DeviceIntegrity struct {
			DeviceRecognitionVerdict []string `json:"deviceRecognitionVerdict"`
		} `json:"deviceIntegrity"`
	} `json:"tokenPayloadExternal"`
}

// VerifyIntegrity décode et retourne le verdict d'intégrité Google Play Integrity.
func (v *HTTPGooglePlayIntegrityVerifier) VerifyIntegrity(ctx context.Context, integrityToken string) (PlayIntegrityVerdict, error) {
	cleanTok := strings.TrimSpace(integrityToken)
	if cleanTok == "" {
		return PlayIntegrityVerdict{}, numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Jeton Google Play Integrity manquant.", nil)
	}
	if v.PackageName == "" || v.TokenProvider == nil {
		return PlayIntegrityVerdict{}, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Service Google Play Integrity non configuré.", numan_error.New("missing play integrity config"))
	}
	bearer, err := v.TokenProvider(ctx)
	if err != nil || strings.TrimSpace(bearer) == "" {
		return PlayIntegrityVerdict{}, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Impossible d'obtenir un jeton d'accès Google Play Integrity.", err)
	}

	bodyBytes, err := json.Marshal(decodeIntegrityTokenRequest{IntegrityToken: cleanTok})
	if err != nil {
		return PlayIntegrityVerdict{}, numan_error.NewInternal(err)
	}

	endpoint := fmt.Sprintf("%s/v1/%s:decodeIntegrityToken", strings.TrimRight(v.BaseURL, "/"), v.PackageName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return PlayIntegrityVerdict{}, numan_error.NewInternal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")

	client := v.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: variables.AttestationHTTPTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return PlayIntegrityVerdict{}, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Échec d'appel Google Play Integrity.", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode != http.StatusOK {
		return PlayIntegrityVerdict{}, numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "La vérification Google Play Integrity a échoué.", numan_error.Errorf("play integrity status %d", resp.StatusCode))
	}

	var decoded decodeIntegrityTokenResponse
	if err := json.Unmarshal(respBytes, &decoded); err != nil {
		return PlayIntegrityVerdict{}, numan_error.NewInternal(err)
	}

	return PlayIntegrityVerdict{
		DeviceRecognitionVerdicts: decoded.TokenPayloadExternal.DeviceIntegrity.DeviceRecognitionVerdict,
		AppRecognitionVerdict:     decoded.TokenPayloadExternal.AppIntegrity.AppRecognitionVerdict,
		PackageName:               decoded.TokenPayloadExternal.RequestDetails.RequestPackageName,
	}, nil
}
