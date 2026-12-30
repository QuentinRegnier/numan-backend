package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

func main() {
	corpusDir := flag.String("corpus", "../tests/vision_benchmark/corpus", "Dossier racine du corpus d'images")
	groundTruth := flag.String("ground-truth", "../tests/vision_benchmark/ground_truth.json", "Chemin optionnel vers ground_truth.json")
	outDir := flag.String("out", "../tests/vision_benchmark/results", "Dossier de sortie des rapports JSON/Markdown")
	workerURL := flag.String("worker-url", "", "URL du worker C++ vision (ex. http://127.0.0.1:8090)")
	signingKey := flag.String("signing-key", "", "Clé HMAC VISION_WORKER_SIGNING_KEYS pour appeler le worker")
	dryRun := flag.Bool("dry-run", false, "Vérifie uniquement la découverte du corpus et des groupes de filiation sans appeler le worker")
	flag.Parse()

	vision_service.ApplyVisionThresholdsFromEnv()

	ds, err := LoadCorpusDataset(*corpusDir, *groundTruth)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Erreur chargement corpus: %v\n", err)
		os.Exit(1)
	}

	hardNegCount := 0
	for _, img := range ds.Images {
		if img.IsHardNegative {
			hardNegCount++
		}
	}

	fmt.Printf("Corpus chargé : %d images (%d originales, %d groupes, %d hard negatives)\n",
		len(ds.Images), len(ds.Originals), len(ds.ByGroup), hardNegCount)
	for gid, imgs := range ds.ByGroup {
		if len(imgs) > 1 {
			fmt.Printf("  Groupe [%s] : %d images liées\n", gid, len(imgs))
		}
	}

	if *dryRun {
		fmt.Println("Mode --dry-run terminé : corpus et groupes de vérité terrain validés.")
		return
	}

	if *workerURL != "" {
		_ = os.Setenv("VISION_WORKER_URL", *workerURL)
	}
	if *signingKey != "" {
		_ = os.Setenv("VISION_WORKER_SIGNING_KEYS", "bench:"+*signingKey)
	}

	ctx := context.Background()
	pdqExt := vision_service.ResolvePDQExtractor()
	orbExt := vision_service.ResolveORBExtractor()
	searchCli := vision_service.ResolveVisualSearchClient()

	if pdqExt == nil || orbExt == nil || searchCli == nil {
		_, _ = fmt.Fprintln(os.Stderr, "Worker vision non configuré. Passez -worker-url http://127.0.0.1:8090 -signing-key <secret> ou utilisez -dry-run.")
		os.Exit(2)
	}

	type indexedImage struct {
		img      CorpusImage
		sha256   string
		pdqHash  []byte
		orbPath  string
		orbCount int
	}

	indexed := make(map[int64]*indexedImage, len(ds.Images))
	var totalOrbDescriptors int
	for _, img := range ds.Images {
		raw, errRead := os.ReadFile(img.AbsPath)
		if errRead != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Impossible de lire %s: %v\n", img.RelPath, errRead)
			continue
		}
		sum := sha256.Sum256(raw)
		shaHex := hex.EncodeToString(sum[:])

		entry := &indexedImage{img: img, sha256: shaHex}
		if resPDQ, errPDQ := pdqExt.ExtractPDQ(ctx, vision_models.PendingPDQBlobItem{
			BlobID: img.ID, SHA256: shaHex, StoragePath: img.RelPath, Format: "jpg",
		}); errPDQ == nil {
			entry.pdqHash = resPDQ.PDQHash
		}
		if resORB, errORB := orbExt.ExtractORB(ctx, vision_models.PendingORBBlobItem{
			BlobID: img.ID, SHA256: shaHex, StoragePath: img.RelPath, Format: "jpg",
		}); errORB == nil {
			entry.orbPath = resORB.FeaturePath
			entry.orbCount = resORB.KeypointsCount
			totalOrbDescriptors += resORB.KeypointsCount
		}
		indexed[img.ID] = entry
	}

	var pairs []PairEvaluation
	var latencies []float64

	for _, orig := range ds.Originals {
		qEntry, ok := indexed[orig.ID]
		if !ok {
			continue
		}
		t0 := time.Now()

		orbByTarget := make(map[int64]int)
		if hits, errH := searchCli.SearchORBCandidates(ctx, orig.ID, qEntry.sha256, orig.RelPath, qEntry.orbPath, len(ds.Images), 64); errH == nil {
			for _, h := range hits {
				orbByTarget[h.BlobID] = h.MatchedDescriptors
			}
		}

		ransacRefs := make([]vision_service.RANSACCandidateRef, 0)
		for _, target := range ds.Images {
			if target.ID == orig.ID {
				continue
			}
			if tEntry, okT := indexed[target.ID]; okT && tEntry.orbPath != "" && orbByTarget[target.ID] > 0 {
				ransacRefs = append(ransacRefs, vision_service.RANSACCandidateRef{BlobID: target.ID, ORBFeaturePath: tEntry.orbPath})
			}
		}
		ransacByTarget := make(map[int64]vision_service.RANSACVerificationResult)
		if qEntry.orbPath != "" && len(ransacRefs) > 0 {
			if vrList, errR := searchCli.VerifyRANSAC(ctx, qEntry.orbPath, ransacRefs, variables.VisionORBLoweRatio, variables.VisionRANSACReprojThreshold); errR == nil {
				for _, vr := range vrList {
					ransacByTarget[vr.BlobID] = vr
				}
			}
		}

		latencies = append(latencies, float64(time.Since(t0).Microseconds())/1000.0)

		for _, target := range ds.Images {
			if target.ID == orig.ID {
				continue
			}
			tEntry, okT := indexed[target.ID]
			if !okT {
				continue
			}
			ev := vision_models.VisualMatchEvidence{
				ExactSHA256Match:   qEntry.sha256 == tEntry.sha256,
				PDQHammingDistance: vision_service.PDQHammingDistance(qEntry.pdqHash, tEntry.pdqHash),
				ORBMatchedPoints:   orbByTarget[target.ID],
			}
			if vr, okR := ransacByTarget[target.ID]; okR {
				ev.RANSACInliers = vr.Inliers
				ev.RANSACInlierRatio = vr.InlierRatio
				ev.HomographyScore = vr.HomographyScore
				ev.HomographyValid = vr.HomographyValid
			}
			pairs = append(pairs, PairEvaluation{QueryID: orig.ID, TargetID: target.ID, Evidence: ev})
		}
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	peakMB := float64(mem.Alloc) / (1024.0 * 1024.0)
	// Taille moyenne d'index par image : 32B PDQ + (52B * keypoints ORB)
	indexBytesPerImg := 32.0
	if len(ds.Images) > 0 {
		indexBytesPerImg += float64(totalOrbDescriptors*52) / float64(len(ds.Images))
	}

	report := BenchmarkReport{
		CorpusImagesCount:  len(ds.Images),
		OriginalsCount:     len(ds.Originals),
		HardNegativesCount: hardNegCount,
		Thresholds: map[string]any{
			"pdq_strong":           variables.VisionPDQStrongThreshold,
			"pdq_probable":         variables.VisionPDQProbableThreshold,
			"orb_max_keypoints":    variables.VisionORBMaxKeypoints,
			"orb_lowe_ratio":       variables.VisionORBLoweRatio,
			"orb_min_probable":     variables.VisionORBMinMatchedPointsProbable,
			"ransac_min_strong":    variables.VisionRANSACMinInliersStrong,
			"ransac_min_probable":  variables.VisionRANSACMinInliersProbable,
			"ransac_reproj_thresh": variables.VisionRANSACReprojThreshold,
		},
	}
	for _, pipe := range []string{PipelinePDQOnly, PipelineORBOnly, PipelinePDQORB, PipelinePDQORBRANSAC} {
		report.Pipelines = append(report.Pipelines, EvaluatePipeline(pipe, ds, pairs, latencies, indexBytesPerImg, peakMB))
	}

	if errMk := os.MkdirAll(*outDir, 0o755); errMk != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Impossible de créer %s: %v\n", *outDir, errMk)
		os.Exit(1)
	}
	jsonBytes, _ := json.MarshalIndent(report, "", "  ")
	_ = os.WriteFile(filepath.Join(*outDir, "benchmark_report.json"), jsonBytes, 0o644)
	md := RenderMarkdownReport(report)
	_ = os.WriteFile(filepath.Join(*outDir, "benchmark_report.md"), []byte(md), 0o644)

	fmt.Println(md)
}
