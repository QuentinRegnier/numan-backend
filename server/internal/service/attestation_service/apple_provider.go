package attestation_service

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const (
	appleDeviceCheckProdBaseURL    = "https://api.devicecheck.apple.com"
	appleDeviceCheckSandboxBaseURL = "https://api.development.devicecheck.apple.com"
)

// DefaultAppleAppAttestVerifier valide structurellement les objets Apple App Attest
// (encodage Base64 non vide, taille minimale cohérente avec une structure CBOR d'attestation,
// et présence du KeyID).
type DefaultAppleAppAttestVerifier struct{}

// VerifyAttestation vérifie la validité structurelle de la preuve App Attest.
func (v *DefaultAppleAppAttestVerifier) VerifyAttestation(_ context.Context, keyID, attestationToken, _ string) error {
	cleanKey := strings.TrimSpace(keyID)
	cleanTok := strings.TrimSpace(attestationToken)
	if cleanKey == "" {
		return numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Identifiant de clé App Attest manquant.", nil)
	}
	if cleanTok == "" {
		return numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Jeton d'attestation App Attest manquant.", nil)
	}
	decoded, err := base64.StdEncoding.DecodeString(cleanTok)
	if err != nil {
		decoded, err = base64.RawURLEncoding.DecodeString(cleanTok)
		if err != nil {
			return numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Format du jeton App Attest invalide.", err)
		}
	}
	if len(decoded) < 16 {
		return numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Preuve App Attest incomplète ou altérée.", nil)
	}
	return nil
}

// HTTPAppleDeviceCheckClient implémente AppleDeviceCheckClient via l'API REST officielle Apple DeviceCheck.
type HTTPAppleDeviceCheckClient struct {
	BaseURL    string
	TeamID     string
	KeyID      string
	PrivateKey *ecdsa.PrivateKey
	HTTPClient *http.Client
}

// NewHTTPAppleDeviceCheckClientFromEnv instancie un client DeviceCheck depuis les variables d'environnement.
func NewHTTPAppleDeviceCheckClientFromEnv() *HTTPAppleDeviceCheckClient {
	baseURL := appleDeviceCheckProdBaseURL
	if strings.EqualFold(strings.TrimSpace(os.Getenv("APPLE_DEVICECHECK_ENV")), "sandbox") {
		baseURL = appleDeviceCheckSandboxBaseURL
	}
	if custom := strings.TrimSpace(os.Getenv("APPLE_DEVICECHECK_BASE_URL")); custom != "" {
		baseURL = strings.TrimRight(custom, "/")
	}
	var privKey *ecdsa.PrivateKey
	if pemRaw := strings.TrimSpace(os.Getenv("APPLE_DEVICECHECK_PRIVATE_KEY")); pemRaw != "" {
		if parsed, err := parseECDSAPrivateKeyPEM([]byte(pemRaw)); err == nil {
			privKey = parsed
		}
	}
	return &HTTPAppleDeviceCheckClient{
		BaseURL:    baseURL,
		TeamID:     strings.TrimSpace(os.Getenv("APPLE_DEVICECHECK_TEAM_ID")),
		KeyID:      strings.TrimSpace(os.Getenv("APPLE_DEVICECHECK_KEY_ID")),
		PrivateKey: privKey,
		HTTPClient: &http.Client{Timeout: variables.AttestationHTTPTimeout},
	}
}

type appleDeviceCheckQueryReq struct {
	DeviceToken   string `json:"device_token"`
	TransactionID string `json:"transaction_id"`
	Timestamp     int64  `json:"timestamp"`
}

type appleDeviceCheckQueryResp struct {
	Bit0           bool   `json:"bit0"`
	Bit1           bool   `json:"bit1"`
	LastUpdateTime string `json:"last_update_time"`
}

type appleDeviceCheckUpdateReq struct {
	DeviceToken   string `json:"device_token"`
	TransactionID string `json:"transaction_id"`
	Timestamp     int64  `json:"timestamp"`
	Bit0          bool   `json:"bit0"`
	Bit1          bool   `json:"bit1"`
}

// QueryBannedBit interroge Apple DeviceCheck (/v1/query_two_bits) et retourne true si bit0 (Hard Ban) est levé.
func (c *HTTPAppleDeviceCheckClient) QueryBannedBit(ctx context.Context, deviceCheckToken string) (bool, error) {
	if strings.TrimSpace(deviceCheckToken) == "" {
		return false, numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Jeton Apple DeviceCheck manquant.", nil)
	}
	if c.PrivateKey == nil || c.TeamID == "" || c.KeyID == "" {
		return false, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Service Apple DeviceCheck non configuré.", numan_error.New("missing apple devicecheck credentials"))
	}
	jwtToken, err := c.signES256JWT()
	if err != nil {
		return false, numan_error.NewInternal(err)
	}

	nowMs := domain.NowMillis()
	payload := appleDeviceCheckQueryReq{
		DeviceToken:   deviceCheckToken,
		TransactionID: fmt.Sprintf("numan-q-%d", nowMs),
		Timestamp:     nowMs,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return false, numan_error.NewInternal(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/v1/query_two_bits", bytes.NewReader(bodyBytes))
	if err != nil {
		return false, numan_error.NewInternal(err)
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Content-Type", "application/json")

	client := c.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		return false, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Échec de vérification Apple DeviceCheck.", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	// Apple renvoie 200 avec "Failed to find bit state" lorsqu'aucun bit n'a encore jamais été écrit pour l'appareil.
	if resp.StatusCode == http.StatusOK && strings.Contains(string(respBody), "Failed to find bit state") {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Échec de validation Apple DeviceCheck.", numan_error.Errorf("apple devicecheck status %d", resp.StatusCode))
	}

	var parsed appleDeviceCheckQueryResp
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return false, numan_error.NewInternal(err)
	}
	return parsed.Bit0, nil
}

// MarkDeviceBanned écrit bit0=true côté Apple DeviceCheck (/v1/update_two_bits) pour persister un Hard Ban matériel.
func (c *HTTPAppleDeviceCheckClient) MarkDeviceBanned(ctx context.Context, deviceCheckToken string) error {
	if strings.TrimSpace(deviceCheckToken) == "" {
		return nil
	}
	if c.PrivateKey == nil || c.TeamID == "" || c.KeyID == "" {
		return numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Service Apple DeviceCheck non configuré.", numan_error.New("missing apple devicecheck credentials"))
	}
	jwtToken, err := c.signES256JWT()
	if err != nil {
		return numan_error.NewInternal(err)
	}

	nowMs := domain.NowMillis()
	payload := appleDeviceCheckUpdateReq{
		DeviceToken:   deviceCheckToken,
		TransactionID: fmt.Sprintf("numan-ban-%d", nowMs),
		Timestamp:     nowMs,
		Bit0:          true,
		Bit1:          false,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return numan_error.NewInternal(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/v1/update_two_bits", bytes.NewReader(bodyBytes))
	if err != nil {
		return numan_error.NewInternal(err)
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Content-Type", "application/json")

	client := c.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		return numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Impossible de marquer l'appareil sur Apple DeviceCheck.", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Refus Apple DeviceCheck lors du marquage appareil.", numan_error.Errorf("apple devicecheck update status %d", resp.StatusCode))
	}
	return nil
}

func (c *HTTPAppleDeviceCheckClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: variables.AttestationHTTPTimeout}
}

func (c *HTTPAppleDeviceCheckClient) signES256JWT() (string, error) {
	headerJSON, _ := json.Marshal(map[string]string{
		"alg": "ES256",
		"kid": c.KeyID,
	})
	claimsJSON, _ := json.Marshal(map[string]any{
		"iss": c.TeamID,
		"iat": time.Now().UTC().Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, c.PrivateKey, digest[:])
	if err != nil {
		return "", err
	}
	sig := encodeECDSAP256RawSig(r, s)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func encodeECDSAP256RawSig(r, s *big.Int) []byte {
	const keyBytes = 32
	out := make([]byte, keyBytes*2)
	r.FillBytes(out[:keyBytes])
	s.FillBytes(out[keyBytes:])
	return out
}

func parseECDSAPrivateKeyPEM(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, numan_error.New("invalid PEM block for Apple DeviceCheck private key")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if ecKey, ok := key.(*ecdsa.PrivateKey); ok {
			return ecKey, nil
		}
	}
	return x509.ParseECPrivateKey(block.Bytes)
}
