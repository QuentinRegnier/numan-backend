package main

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// PipelineName identifie les 4 configurations comparées par le benchmark.
const (
	PipelinePDQOnly      = "pdq_only"
	PipelineORBOnly      = "orb_only"
	PipelinePDQORB       = "pdq_orb"
	PipelinePDQORBRANSAC = "pdq_orb_ransac"
)

// PairEvaluation représente les signaux bruts mesurés entre une image requête (originale) et une image cible.
type PairEvaluation struct {
	QueryID  int64
	TargetID int64
	Evidence vision_models.VisualMatchEvidence
}

// FamilyMetrics résume le recall sur une famille de transformation spécifique.
type FamilyMetrics struct {
	Family   string  `json:"family"`
	Expected int     `json:"expected"`
	Found    int     `json:"found"`
	Missed   int     `json:"missed"`
	Recall   float64 `json:"recall"`
}

// PipelineMetrics regroupe toutes les métriques exigées pour une configuration donnée.
type PipelineMetrics struct {
	Pipeline            string          `json:"pipeline"`
	TruePositives       int             `json:"true_positives"`
	FalsePositives      int             `json:"false_positives"`
	FalseNegatives      int             `json:"false_negatives"`
	Recall              float64         `json:"recall"`
	Precision           float64         `json:"precision"`
	F1Score             float64         `json:"f1_score"`
	HardNegativeFP      int             `json:"hard_negative_fp"`
	MeanSearchLatencyMs float64         `json:"mean_search_latency_ms"`
	P95SearchLatencyMs  float64         `json:"p95_search_latency_ms"`
	IndexBytesPerImage  float64         `json:"index_bytes_per_image"`
	PeakAllocMB         float64         `json:"peak_alloc_mb"`
	ByFamily            []FamilyMetrics `json:"by_family"`
}

// BenchmarkReport est le rapport consolidé exporté en JSON et Markdown.
type BenchmarkReport struct {
	CorpusImagesCount  int               `json:"corpus_images_count"`
	OriginalsCount     int               `json:"originals_count"`
	HardNegativesCount int               `json:"hard_negatives_count"`
	Thresholds         map[string]any    `json:"thresholds"`
	Pipelines          []PipelineMetrics `json:"pipelines"`
}

// IsPositiveDecision applique la règle de décision propre à chacune des 4 configurations.
func IsPositiveDecision(pipeline string, ev vision_models.VisualMatchEvidence) bool {
	if ev.ExactSHA256Match {
		return true
	}
	pdqMax := variables.VisionPDQProbableThreshold
	if pdqMax <= 0 {
		pdqMax = 63
	}
	orbMin := variables.VisionORBMinMatchedPointsProbable
	if orbMin <= 0 {
		orbMin = 30
	}
	ransacMin := variables.VisionRANSACMinInliersProbable
	if ransacMin <= 0 {
		ransacMin = 12
	}

	pdqHit := ev.PDQHammingDistance >= 0 && ev.PDQHammingDistance <= pdqMax
	orbHit := ev.ORBMatchedPoints >= orbMin
	ransacHit := ev.HomographyValid && ev.RANSACInliers >= ransacMin

	switch pipeline {
	case PipelinePDQOnly:
		return pdqHit
	case PipelineORBOnly:
		return orbHit
	case PipelinePDQORB:
		return pdqHit || orbHit
	case PipelinePDQORBRANSAC:
		pdqStrong := variables.VisionPDQStrongThreshold
		if pdqStrong <= 0 {
			pdqStrong = 31
		}
		// PDQ très proche (<= 31) OU validation géométrique RANSAC cohérente
		return (ev.PDQHammingDistance >= 0 && ev.PDQHammingDistance <= pdqStrong) || ransacHit
	default:
		return false
	}
}

// EvaluatePipeline calcule Recall, Precision, F1, FP/FN et Recall par famille à partir des paires évaluées.
func EvaluatePipeline(
	pipeline string,
	ds CorpusDataset,
	pairs []PairEvaluation,
	latenciesMs []float64,
	indexBytesPerImg float64,
	peakAllocMB float64,
) PipelineMetrics {
	byID := make(map[int64]CorpusImage, len(ds.Images))
	for _, img := range ds.Images {
		byID[img.ID] = img
	}

	pairMap := make(map[[2]int64]vision_models.VisualMatchEvidence, len(pairs))
	for _, p := range pairs {
		pairMap[[2]int64{p.QueryID, p.TargetID}] = p.Evidence
	}

	famExpected := make(map[string]int)
	famFound := make(map[string]int)

	var tp, fp, fn, hardNegFP int
	for _, q := range ds.Originals {
		for _, target := range ds.Images {
			if target.ID == q.ID {
				continue
			}
			expectedPositive := !target.IsHardNegative && target.GroupID == q.GroupID
			ev, hasEv := pairMap[[2]int64{q.ID, target.ID}]
			predicted := hasEv && IsPositiveDecision(pipeline, ev)

			if expectedPositive {
				famExpected[target.Family]++
				if predicted {
					tp++
					famFound[target.Family]++
				} else {
					fn++
				}
			} else if predicted {
				fp++
				if target.IsHardNegative {
					hardNegFP++
				}
			}
		}
	}

	recall := safeRatio(tp, tp+fn)
	precision := safeRatio(tp, tp+fp)
	f1 := 0.0
	if recall+precision > 0 {
		f1 = 2 * recall * precision / (recall + precision)
	}

	families := make([]FamilyMetrics, 0, len(famExpected))
	for fam, exp := range famExpected {
		found := famFound[fam]
		families = append(families, FamilyMetrics{
			Family:   fam,
			Expected: exp,
			Found:    found,
			Missed:   exp - found,
			Recall:   round4(safeRatio(found, exp)),
		})
	}
	sort.Slice(families, func(i, j int) bool { return families[i].Family < families[j].Family })

	meanLat, p95Lat := latencyStats(latenciesMs)
	return PipelineMetrics{
		Pipeline:            pipeline,
		TruePositives:       tp,
		FalsePositives:      fp,
		FalseNegatives:      fn,
		Recall:              round4(recall),
		Precision:           round4(precision),
		F1Score:             round4(f1),
		HardNegativeFP:      hardNegFP,
		MeanSearchLatencyMs: round4(meanLat),
		P95SearchLatencyMs:  round4(p95Lat),
		IndexBytesPerImage:  round4(indexBytesPerImg),
		PeakAllocMB:         round4(peakAllocMB),
		ByFamily:            families,
	}
}

// RenderMarkdownReport génère un rapport Markdown lisible pour calibration empirique.
func RenderMarkdownReport(rep BenchmarkReport) string {
	var b strings.Builder
	b.WriteString("# Rapport Benchmark Vision — Filiation Visuelle\n\n")
	_, _ = fmt.Fprintf(&b, "- **Images totales** : %d (%d originales, %d hard negatives)\n\n",
		rep.CorpusImagesCount, rep.OriginalsCount, rep.HardNegativesCount)

	b.WriteString("## Comparaison globale des 4 configurations\n\n")
	b.WriteString("| Pipeline | Recall | Precision | F1 | TP | FP | FN | Hard-Neg FP | Latence moy (ms) | Latence p95 (ms) | Index/img (Ko) |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, p := range rep.Pipelines {
		_, _ = fmt.Fprintf(&b, "| `%s` | %.2f%% | %.2f%% | %.4f | %d | %d | %d | %d | %.2f | %.2f | %.2f |\n",
			p.Pipeline, p.Recall*100, p.Precision*100, p.F1Score,
			p.TruePositives, p.FalsePositives, p.FalseNegatives, p.HardNegativeFP,
			p.MeanSearchLatencyMs, p.P95SearchLatencyMs, p.IndexBytesPerImage/1024.0)
	}
	b.WriteString("\n## Détail du Recall par famille de transformation\n\n")
	for _, p := range rep.Pipelines {
		_, _ = fmt.Fprintf(&b, "### `%s`\n\n", p.Pipeline)
		if len(p.ByFamily) == 0 {
			b.WriteString("_Aucune variante positive évaluée._\n\n")
			continue
		}
		b.WriteString("| Famille | Attendus | Retrouvés | Manqués (FN) | Recall |\n")
		b.WriteString("|---|---:|---:|---:|---:|\n")
		for _, f := range p.ByFamily {
			_, _ = fmt.Fprintf(&b, "| `%s` | %d | %d | %d | %.2f%% |\n", f.Family, f.Expected, f.Found, f.Missed, f.Recall*100)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func safeRatio(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func latencyStats(vals []float64) (float64, float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	var sum float64
	for _, v := range cp {
		sum += v
	}
	p95Idx := max(int(math.Ceil(0.95*float64(len(cp))))-1, 0)
	if p95Idx >= len(cp) {
		p95Idx = len(cp) - 1
	}
	return sum / float64(len(cp)), cp[p95Idx]
}
