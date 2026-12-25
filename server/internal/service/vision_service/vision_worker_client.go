package vision_service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// PDQExtractionResult représente l'empreinte perceptuelle PDQ 256 bits retournée par le worker C++ isolé.
type PDQExtractionResult struct {
	PDQHash     []byte
	PDQQuality  int16
	AlgoVersion string
}

// ORBExtractionResult représente les descripteurs ORB extraits par le worker C++ OpenCV isolé.
type ORBExtractionResult struct {
	KeypointsCount int
	FeaturePath    string
	AlgoVersion    string
}

// VisualIndexRebuildResult résume un lot de reconstruction/compaction de l'index binaire NVMe.
type VisualIndexRebuildResult struct {
	IndexedBlobs int
	SkippedBlobs int
	IndexBackend string
}

// PDQExtractor abstrait l'appel au worker C++ Meta PDQ isolé (serverless/vision/).
type PDQExtractor interface {
	ExtractPDQ(ctx context.Context, item vision_models.PendingPDQBlobItem) (PDQExtractionResult, error)
}

// ORBExtractor abstrait l'appel au worker C++ OpenCV ORB isolé (serverless/vision/).
type ORBExtractor interface {
	ExtractORB(ctx context.Context, item vision_models.PendingORBBlobItem) (ORBExtractionResult, error)
}

// VisualIndexRebuilder abstrait la reconstruction/compaction de l'index binaire Faiss/inversé sur NVMe.
type VisualIndexRebuilder interface {
	RebuildIndexChunk(ctx context.Context, items []vision_models.RebuildVisualIndexItem, finalize bool) (VisualIndexRebuildResult, error)
}

// ORBCandidateHit représente un candidat retourné par l'index binaire NVMe (Faiss ou inversé).
type ORBCandidateHit struct {
	BlobID             int64   `json:"blob_id"`
	MatchedDescriptors int     `json:"matched_descriptors"`
	BestHamming        int     `json:"best_hamming"`
	MeanHamming        float64 `json:"mean_hamming"`
}

// RANSACCandidateRef désigne un candidat à vérifier géométriquement par homographie RANSAC.
type RANSACCandidateRef struct {
	BlobID         int64  `json:"blob_id"`
	ORBFeaturePath string `json:"orb_feature_path"`
}

// RANSACVerificationResult contient les preuves géométriques retournées par OpenCV RANSAC.
type RANSACVerificationResult struct {
	BlobID          int64   `json:"blob_id"`
	GoodMatches     int     `json:"good_matches"`
	Inliers         int     `json:"inliers"`
	InlierRatio     float64 `json:"inlier_ratio"`
	HomographyScore float64 `json:"homography_score"`
	HomographyValid bool    `json:"homography_valid"`
}

// VisualSearchClient abstrait la recherche ORB et la vérification géométrique RANSAC auprès du worker C++.
type VisualSearchClient interface {
	SearchORBCandidates(ctx context.Context, blobID int64, sha256Hex, storagePath, orbFeaturePath string, topK, maxHamming int) ([]ORBCandidateHit, error)
	VerifyRANSAC(ctx context.Context, queryORBFeaturePath string, candidates []RANSACCandidateRef, loweRatio, reprojThreshold float64) ([]RANSACVerificationResult, error)
}

var (
	visionClientMu       sync.RWMutex
	pdqExtractor         PDQExtractor
	orbExtractor         ORBExtractor
	visualIndexRebuilder VisualIndexRebuilder
	visualSearchClient   VisualSearchClient
)

// SetPDQExtractor permet d'injecter un client/stub PDQExtractor (tests ou override runtime).
func SetPDQExtractor(ext PDQExtractor) {
	visionClientMu.Lock()
	pdqExtractor = ext
	visionClientMu.Unlock()
}

// SetORBExtractor permet d'injecter un client/stub ORBExtractor (tests ou override runtime).
func SetORBExtractor(ext ORBExtractor) {
	visionClientMu.Lock()
	orbExtractor = ext
	visionClientMu.Unlock()
}

// SetVisualIndexRebuilder permet d'injecter un client/stub VisualIndexRebuilder (tests ou override runtime).
func SetVisualIndexRebuilder(reb VisualIndexRebuilder) {
	visionClientMu.Lock()
	visualIndexRebuilder = reb
	visionClientMu.Unlock()
}

// SetVisualSearchClient permet d'injecter un client/stub VisualSearchClient (tests ou override runtime).
func SetVisualSearchClient(cli VisualSearchClient) {
	visionClientMu.Lock()
	visualSearchClient = cli
	visionClientMu.Unlock()
}

// ResolveVisualSearchClient retourne le client injecté ou un client HTTP HMAC vers VISION_WORKER_URL.
func ResolveVisualSearchClient() VisualSearchClient {
	visionClientMu.RLock()
	cli := visualSearchClient
	visionClientMu.RUnlock()
	if cli != nil {
		return cli
	}
	client := newDefaultHTTPVisionWorkerClient()
	if client == nil {
		return nil
	}
	return client
}

func newDefaultHTTPVisionWorkerClient() *httpVisionWorkerClient {
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("VISION_WORKER_URL")), "/")
	if baseURL == "" {
		return nil
	}
	return &httpVisionWorkerClient{
		baseURL:    baseURL,
		signingKey: parsePrimaryVisionSigningKey(os.Getenv("VISION_WORKER_SIGNING_KEYS")),
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

// ResolvePDQExtractor retourne l'extracteur injecté ou un client HTTP HMAC vers VISION_WORKER_URL.
func ResolvePDQExtractor() PDQExtractor {
	visionClientMu.RLock()
	ext := pdqExtractor
	visionClientMu.RUnlock()
	if ext != nil {
		return ext
	}
	client := newDefaultHTTPVisionWorkerClient()
	if client == nil {
		return nil
	}
	return client
}

// ResolveORBExtractor retourne l'extracteur ORB injecté ou un client HTTP HMAC vers VISION_WORKER_URL.
func ResolveORBExtractor() ORBExtractor {
	visionClientMu.RLock()
	ext := orbExtractor
	visionClientMu.RUnlock()
	if ext != nil {
		return ext
	}
	client := newDefaultHTTPVisionWorkerClient()
	if client == nil {
		return nil
	}
	return client
}

// ResolveVisualIndexRebuilder retourne le rebuilder injecté ou un client HTTP HMAC vers VISION_WORKER_URL.
func ResolveVisualIndexRebuilder() VisualIndexRebuilder {
	visionClientMu.RLock()
	reb := visualIndexRebuilder
	visionClientMu.RUnlock()
	if reb != nil {
		return reb
	}
	client := newDefaultHTTPVisionWorkerClient()
	if client == nil {
		return nil
	}
	return client
}

func parsePrimaryVisionSigningKey(raw string) []byte {
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if idx := strings.IndexByte(entry, ':'); idx >= 0 {
			entry = strings.TrimSpace(entry[idx+1:])
		}
		if entry != "" {
			return []byte(entry)
		}
	}
	return nil
}

type httpVisionWorkerClient struct {
	baseURL    string
	signingKey []byte
	httpClient *http.Client
}

type visionPDQRequest struct {
	BlobID      int64  `json:"blob_id"`
	SHA256      string `json:"sha256"`
	StoragePath string `json:"storage_path"`
	Format      string `json:"format"`
}

type visionPDQResponse struct {
	PDQHashHex  string `json:"pdq_hash_hex"`
	PDQQuality  int16  `json:"pdq_quality"`
	AlgoVersion string `json:"algo_version"`
}

func (c *httpVisionWorkerClient) ExtractPDQ(ctx context.Context, item vision_models.PendingPDQBlobItem) (PDQExtractionResult, error) {
	body, err := json.Marshal(visionPDQRequest{
		BlobID:      item.BlobID,
		SHA256:      item.SHA256,
		StoragePath: item.StoragePath,
		Format:      item.Format,
	})
	if err != nil {
		return PDQExtractionResult{}, numan_error.NewInternal(err)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/internal/vision/v1/extract/pdq", bytes.NewReader(body))
	if errReq != nil {
		return PDQExtractionResult{}, numan_error.NewInternal(errReq)
	}
	req.Header.Set("Content-Type", "application/json")

	if len(c.signingKey) > 0 {
		ts := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
		mac := hmac.New(sha256.New, c.signingKey)
		_, _ = mac.Write([]byte(ts))
		_, _ = mac.Write([]byte("."))
		_, _ = mac.Write(body)
		req.Header.Set("X-Vision-Timestamp", ts)
		req.Header.Set("X-Vision-Signature", hex.EncodeToString(mac.Sum(nil)))
	}

	resp, errDo := c.httpClient.Do(req)
	if errDo != nil {
		return PDQExtractionResult{}, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Worker vision indisponible.", errDo)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	respBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return PDQExtractionResult{}, numan_error.NewInternal(errRead)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PDQExtractionResult{}, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeServiceUnavailable,
			fmt.Sprintf("Le worker vision a retourné le statut HTTP %d.", resp.StatusCode),
			numan_error.Errorf("vision worker status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes))),
		)
	}

	var parsed visionPDQResponse
	if errUn := json.Unmarshal(respBytes, &parsed); errUn != nil {
		return PDQExtractionResult{}, numan_error.NewInternal(errUn)
	}
	rawHash, errHex := hex.DecodeString(strings.TrimSpace(parsed.PDQHashHex))
	if errHex != nil || len(rawHash) != 32 {
		return PDQExtractionResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Empreinte PDQ invalide retournée par le worker vision.", errHex)
	}
	if parsed.PDQQuality < 0 || parsed.PDQQuality > 100 {
		return PDQExtractionResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Qualité PDQ hors bornes retournée par le worker vision.", nil)
	}
	algoVer := strings.TrimSpace(parsed.AlgoVersion)
	if algoVer == "" {
		algoVer = "pdq-v1"
	}

	return PDQExtractionResult{
		PDQHash:     rawHash,
		PDQQuality:  parsed.PDQQuality,
		AlgoVersion: algoVer,
	}, nil
}

type visionORBRequest struct {
	BlobID       int64  `json:"blob_id"`
	SHA256       string `json:"sha256"`
	StoragePath  string `json:"storage_path"`
	Format       string `json:"format"`
	MaxKeypoints int    `json:"max_keypoints"`
}

type visionORBResponse struct {
	ORBKeypointsCount int    `json:"orb_keypoints_count"`
	ORBFeaturePath    string `json:"orb_feature_path"`
	AlgoVersion       string `json:"algo_version"`
}

type visionRebuildRequest struct {
	Items    []vision_models.RebuildVisualIndexItem `json:"items"`
	Finalize bool                                   `json:"finalize"`
}

type visionRebuildResponse struct {
	IndexedBlobs int    `json:"indexed_blobs"`
	SkippedBlobs int    `json:"skipped_blobs"`
	IndexBackend string `json:"index_backend"`
}

func (c *httpVisionWorkerClient) doSignedPOST(ctx context.Context, path string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, numan_error.NewInternal(err)
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if errReq != nil {
		return nil, numan_error.NewInternal(errReq)
	}
	req.Header.Set("Content-Type", "application/json")
	if len(c.signingKey) > 0 {
		ts := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
		mac := hmac.New(sha256.New, c.signingKey)
		_, _ = mac.Write([]byte(ts))
		_, _ = mac.Write([]byte("."))
		_, _ = mac.Write(body)
		req.Header.Set("X-Vision-Timestamp", ts)
		req.Header.Set("X-Vision-Signature", hex.EncodeToString(mac.Sum(nil)))
	}

	resp, errDo := c.httpClient.Do(req)
	if errDo != nil {
		return nil, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Worker vision indisponible.", errDo)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	respBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if errRead != nil {
		return nil, numan_error.NewInternal(errRead)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeServiceUnavailable,
			fmt.Sprintf("Le worker vision a retourné le statut HTTP %d.", resp.StatusCode),
			numan_error.Errorf("vision worker status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes))),
		)
	}
	return respBytes, nil
}

func (c *httpVisionWorkerClient) ExtractORB(ctx context.Context, item vision_models.PendingORBBlobItem) (ORBExtractionResult, error) {
	maxKP := variables.VisionORBMaxKeypoints
	if maxKP <= 0 {
		maxKP = 1000
	}
	respBytes, err := c.doSignedPOST(ctx, "/internal/vision/v1/extract/orb", visionORBRequest{
		BlobID:       item.BlobID,
		SHA256:       item.SHA256,
		StoragePath:  item.StoragePath,
		Format:       item.Format,
		MaxKeypoints: maxKP,
	})
	if err != nil {
		return ORBExtractionResult{}, err
	}
	var parsed visionORBResponse
	if errUn := json.Unmarshal(respBytes, &parsed); errUn != nil {
		return ORBExtractionResult{}, numan_error.NewInternal(errUn)
	}
	featurePath := strings.TrimSpace(parsed.ORBFeaturePath)
	if featurePath == "" || strings.Contains(featurePath, "..") {
		return ORBExtractionResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Chemin de descripteurs ORB invalide retourné par le worker vision.", nil)
	}
	if parsed.ORBKeypointsCount < 0 {
		return ORBExtractionResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Nombre de keypoints ORB négatif retourné par le worker vision.", nil)
	}
	algoVer := strings.TrimSpace(parsed.AlgoVersion)
	if algoVer == "" {
		algoVer = "orb-v1"
	}
	return ORBExtractionResult{
		KeypointsCount: parsed.ORBKeypointsCount,
		FeaturePath:    featurePath,
		AlgoVersion:    algoVer,
	}, nil
}

func (c *httpVisionWorkerClient) RebuildIndexChunk(ctx context.Context, items []vision_models.RebuildVisualIndexItem, finalize bool) (VisualIndexRebuildResult, error) {
	respBytes, err := c.doSignedPOST(ctx, "/internal/vision/v1/index/rebuild", visionRebuildRequest{
		Items:    items,
		Finalize: finalize,
	})
	if err != nil {
		return VisualIndexRebuildResult{}, err
	}
	var parsed visionRebuildResponse
	if errUn := json.Unmarshal(respBytes, &parsed); errUn != nil {
		return VisualIndexRebuildResult{}, numan_error.NewInternal(errUn)
	}
	return VisualIndexRebuildResult(parsed), nil
}

type visionSearchCandidatesRequest struct {
	BlobID         int64  `json:"blob_id"`
	SHA256         string `json:"sha256"`
	StoragePath    string `json:"storage_path"`
	ORBFeaturePath string `json:"orb_feature_path"`
	TopK           int    `json:"top_k"`
	MaxHamming     int    `json:"max_hamming"`
}

type visionSearchCandidatesResponse struct {
	IndexBackend string            `json:"index_backend"`
	Candidates   []ORBCandidateHit `json:"candidates"`
}

type visionVerifyRANSACRequest struct {
	QueryORBFeaturePath   string               `json:"query_orb_feature_path"`
	LoweRatio             float64              `json:"lowe_ratio"`
	RANSACReprojThreshold float64              `json:"ransac_reproj_threshold"`
	Candidates            []RANSACCandidateRef `json:"candidates"`
}

type visionVerifyRANSACResponse struct {
	Results []RANSACVerificationResult `json:"results"`
}

func (c *httpVisionWorkerClient) SearchORBCandidates(ctx context.Context, blobID int64, sha256Hex, storagePath, orbFeaturePath string, topK, maxHamming int) ([]ORBCandidateHit, error) {
	respBytes, err := c.doSignedPOST(ctx, "/internal/vision/v1/search/candidates", visionSearchCandidatesRequest{
		BlobID:         blobID,
		SHA256:         sha256Hex,
		StoragePath:    storagePath,
		ORBFeaturePath: orbFeaturePath,
		TopK:           topK,
		MaxHamming:     maxHamming,
	})
	if err != nil {
		return nil, err
	}
	var parsed visionSearchCandidatesResponse
	if errUn := json.Unmarshal(respBytes, &parsed); errUn != nil {
		return nil, numan_error.NewInternal(errUn)
	}
	return parsed.Candidates, nil
}

func (c *httpVisionWorkerClient) VerifyRANSAC(ctx context.Context, queryORBFeaturePath string, candidates []RANSACCandidateRef, loweRatio, reprojThreshold float64) ([]RANSACVerificationResult, error) {
	if len(candidates) == 0 || strings.TrimSpace(queryORBFeaturePath) == "" {
		return []RANSACVerificationResult{}, nil
	}
	respBytes, err := c.doSignedPOST(ctx, "/internal/vision/v1/verify/ransac", visionVerifyRANSACRequest{
		QueryORBFeaturePath:   queryORBFeaturePath,
		LoweRatio:             loweRatio,
		RANSACReprojThreshold: reprojThreshold,
		Candidates:            candidates,
	})
	if err != nil {
		return nil, err
	}
	var parsed visionVerifyRANSACResponse
	if errUn := json.Unmarshal(respBytes, &parsed); errUn != nil {
		return nil, numan_error.NewInternal(errUn)
	}
	return parsed.Results, nil
}
