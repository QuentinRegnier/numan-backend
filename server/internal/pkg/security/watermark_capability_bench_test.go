package security

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"runtime"
	"sync"
	"testing"
)

func benchWatermarkConfig() *WatermarkSignerConfig {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	cfg := &WatermarkSignerConfig{
		Algorithm:  "ed25519",
		Audience:   WatermarkCapabilityAudience,
		ActiveKID:  "wm-v1",
		Ed25519Key: priv,
		TTLSeconds: 300,
	}
	cfg.PreparePrecomputedFragments()
	return cfg
}

func benchWatermarkInputs(n int) []WatermarkCapabilityInput {
	in := make([]WatermarkCapabilityInput, n)
	for i := 0; i < n; i++ {
		in[i] = WatermarkCapabilityInput{
			MediaID:            int64(300001 + i),
			ObjectKey:          "users/1001/avatars/profile_300001.avif",
			ObjectVersionOrTag: "v1:1735000000000",
			AuthorID:           int64(1001 + i),
			RecipientID:        1001,
			ContextType:        0,
			ContextID:          0,
		}
	}
	return in
}

func BenchmarkWatermarkStage_Rand12B(b *testing.B) {
	var buf [12]byte
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = rand.Read(buf[:])
	}
}

func BenchmarkWatermarkStage_Ed25519Sign(b *testing.B) {
	cfg := benchWatermarkConfig()
	payload := make([]byte, 240)
	_, _ = rand.Read(payload)
	var b64 [320]byte
	base64.RawURLEncoding.Encode(b64[:], payload)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ed25519.Sign(cfg.Ed25519Key, b64[:])
	}
}

func BenchmarkWatermark_SingleURL_Ed25519(b *testing.B) {
	cfg := benchWatermarkConfig()
	in := benchWatermarkInputs(1)[0]
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = IssueWatermarkCapabilityURL("https://wm.numan.app", cfg, in)
	}
}

func BenchmarkWatermark_Batch20URLs_Ed25519(b *testing.B) {
	cfg := benchWatermarkConfig()
	inputs := benchWatermarkInputs(20)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = IssueWatermarkCapabilityURLsBatch("https://wm.numan.app", cfg, inputs)
	}
}

func BenchmarkWatermark_Batch50URLs_Ed25519(b *testing.B) {
	cfg := benchWatermarkConfig()
	inputs := benchWatermarkInputs(50)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = IssueWatermarkCapabilityURLsBatch("https://wm.numan.app", cfg, inputs)
	}
}

func BenchmarkWatermark_Batch20URLs_WorkerPoolVsSequential(b *testing.B) {
	cfg := benchWatermarkConfig()
	inputs := benchWatermarkInputs(20)
	prefix := formatWatermarkURLPrefix("https://wm.numan.app")
	sigRawLen, ttl, _ := validateWatermarkSignerConfig(cfg)
	bootID, _ := getWatermarkBootID()
	var ps [96]byte
	var ks [64]byte
	staticPrefix, staticKID := resolveStaticFragments(cfg, &ps, &ks)

	b.Run("Sequential", func(b *testing.B) {
		var jtiBuf [20 * watermarkJTIRandomBytes]byte
		out := make([]string, 20)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = rand.Read(jtiBuf[:])
			baseSeq := watermarkJTISeq.Add(20) - 19
			sc := watermarkScratchPool.Get().(*watermarkScratch)
			for j := 0; j < 20; j++ {
				off := j * watermarkJTIRandomBytes
				out[j], _ = issueWatermarkCapabilityWithScratch(prefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, 1735000000, bootID, baseSeq+uint64(j), inputs[j], jtiBuf[off:off+watermarkJTIRandomBytes], nil, sc)
			}
			watermarkScratchPool.Put(sc)
		}
	})

	b.Run("PersistentPool", func(b *testing.B) {
		type chunkJob struct {
			lo, hi  int
			baseSeq uint64
			jtiBuf  []byte
			out     []string
			wg      *sync.WaitGroup
		}
		workers := runtime.GOMAXPROCS(0)
		ch := make(chan chunkJob, workers*2)
		stop := make(chan struct{})
		for w := 0; w < workers-1; w++ {
			go func() {
				sc := watermarkScratchPool.Get().(*watermarkScratch)
				defer watermarkScratchPool.Put(sc)
				for {
					select {
					case <-stop:
						return
					case job := <-ch:
						for j := job.lo; j < job.hi; j++ {
							off := j * watermarkJTIRandomBytes
							job.out[j], _ = issueWatermarkCapabilityWithScratch(prefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, 1735000000, bootID, job.baseSeq+uint64(j), inputs[j], job.jtiBuf[off:off+watermarkJTIRandomBytes], nil, sc)
						}
						job.wg.Done()
					}
				}
			}()
		}
		defer close(stop)

		var jtiBuf [20 * watermarkJTIRandomBytes]byte
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = rand.Read(jtiBuf[:])
			baseSeq := watermarkJTISeq.Add(20) - 19
			out := make([]string, 20)
			var wg sync.WaitGroup
			chunkSize := (20 + 4 - 1) / 4
			for w := 1; w < 4; w++ {
				lo := w * chunkSize
				hi := lo + chunkSize
				if hi > 20 {
					hi = 20
				}
				wg.Add(1)
				ch <- chunkJob{lo: lo, hi: hi, baseSeq: baseSeq, jtiBuf: jtiBuf[:], out: out, wg: &wg}
			}
			sc := watermarkScratchPool.Get().(*watermarkScratch)
			for j := 0; j < chunkSize; j++ {
				off := j * watermarkJTIRandomBytes
				out[j], _ = issueWatermarkCapabilityWithScratch(prefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, 1735000000, bootID, baseSeq+uint64(j), inputs[j], jtiBuf[off:off+watermarkJTIRandomBytes], nil, sc)
			}
			watermarkScratchPool.Put(sc)
			wg.Wait()
		}
	})
}
