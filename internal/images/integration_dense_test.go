package images_test

// Integration tests for issue #20: high text-density screenshots.
// Real images.Processor + real gemini.Client against the fake Gemini REST
// endpoint from integration_test.go. No network / API key needed.
//
// API assumptions live ONLY in the adapter block below; fix names there once
// coder's API is final, then remove the `denwip` build tag.

import (
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/al03034132/devto-blog-translation-tool/internal/images"
)

// ---------- adapter block (single place to fix API drift) ----------

// withSkipDense toggles the density/type skip (env IMAGE_SKIP_DENSE equivalent).
func withSkipDense(p *images.Processor, on bool) *images.Processor { return p.WithSkipDense(on) }

// withRetryBudget sets the per-image total retry time cap.
func withRetryBudget(p *images.Processor, d time.Duration) *images.Processor {
	return p.WithImageTimeBudget(d)
}

// withDensity sets chars-per-megapixel threshold (0 = disabled).
func withDensity(p *images.Processor, perMP int) *images.Processor { return p.WithMaxCharsPerMP(perMP) }

// statDense returns count of images skipped for density / screenshot type.
// Sums every Stats field whose name starts with "SkippedDense" or "SkippedScreenshot"
// so either naming works; TooDense (legacy char cap) is counted separately.
func statDense(st images.Stats) int {
	v := reflect.ValueOf(st)
	n := 0
	for i := 0; i < v.NumField(); i++ {
		name := v.Type().Field(i).Name
		if strings.HasPrefix(name, "SkippedDense") || strings.HasPrefix(name, "SkippedScreenshot") {
			n += int(v.Field(i).Int())
		}
	}
	return n
}

// JSON payloads (field names per issue #20 plan; adjust if coder differs).
func detectJSON(chars int, imageType string) string {
	return fmt.Sprintf(`{"has_chinese_text": true, "chinese_char_count": %d, "image_type": %q}`, chars, imageType)
}

func verifyJSON(chinese, preserves, garbled, cropped bool, reason string) string {
	return fmt.Sprintf(`{"has_chinese_text": %t, "preserves_content": %t, "has_garbled_text": %t, "has_cropped_text": %t, "reason": %q}`,
		chinese, preserves, garbled, cropped, reason)
}

// ---------- helpers ----------

func denseSetup(t *testing.T, w, h int) (md string, orig, generated []byte) {
	t.Helper()
	orig = pngBytes(t, w, h, false)
	generated = pngBytes(t, 40, 30, false)
	srv := newImageServer(t, map[string]file{"/s.png": {"image/png", orig}})
	return fmt.Sprintf("# T\n\n![s](%s/s.png)\n", srv.URL), orig, generated
}

func newDenseProcessor(t *testing.T, up *fakeUploader) *images.Processor {
	t.Helper()
	return withNoSleep(newProcessor(t, up)).WithRateLimit(0).WithMaxChineseChars(0)
}

func kindCount(g *fakeGemini, k string) int { return len(g.of(k)) }

// ① terminal / code screenshot -> keep original, no generation, classified in Stats.
func TestDense_TerminalScreenshotKeepsOriginal(t *testing.T) {
	for _, typ := range []string{"terminal_screenshot", "code_screenshot"} {
		t.Run(typ, func(t *testing.T) {
			md, _, gen := denseSetup(t, 800, 600)
			gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
				switch r.Kind {
				case "detect":
					return textResp(detectJSON(40, typ)) // few chars: type alone must trigger skip
				case "generate":
					return imageResp(gen)
				}
				return textResp(verifyJSON(false, true, false, false, "ok"))
			})
			up := &fakeUploader{}
			p := withSkipDense(newDenseProcessor(t, up), true)
			out, logs := run(t, p, md)

			if kindCount(gem, "generate") != 0 || kindCount(gem, "verify") != 0 {
				t.Errorf("must not generate/verify: generate=%d verify=%d", kindCount(gem, "generate"), kindCount(gem, "verify"))
			}
			if len(up.calls) != 0 || strings.Contains(out, "storage.example.com") {
				t.Errorf("original must be kept:\n%s", out)
			}
			st := p.LastStats()
			if statDense(st) != 1 || st.Replaced != 0 || st.FailedTotal() != 0 {
				t.Errorf("stats = %+v", st)
			}
			if !strings.Contains(strings.ToLower(logs), "dense") && !strings.Contains(strings.ToLower(logs), "screenshot") {
				t.Errorf("log should state the skip reason:\n%s", logs)
			}
		})
	}
}

// ① (b) density by chars per megapixel, regardless of declared type.
func TestDense_HighDensityByAreaKeepsOriginal(t *testing.T) {
	md, _, gen := denseSetup(t, 1000, 1000) // 1 MP
	gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectJSON(900, "ui")) // 900 chars / MP
		case "generate":
			return imageResp(gen)
		}
		return textResp(verifyJSON(false, true, false, false, "ok"))
	})
	p := withDensity(withSkipDense(newDenseProcessor(t, &fakeUploader{}), true), 300)
	out, _ := run(t, p, md)
	if kindCount(gem, "generate") != 0 || strings.Contains(out, "storage.example.com") {
		t.Errorf("dense image must be kept:\n%s", out)
	}
	if statDense(p.LastStats()) != 1 {
		t.Errorf("stats = %+v", p.LastStats())
	}
}

// ② low-density diagram still redrawn.
func TestDense_LowDensityStillRedrawn(t *testing.T) {
	md, _, gen := denseSetup(t, 1600, 900)
	gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectJSON(12, "diagram"))
		case "generate":
			return imageResp(gen)
		}
		return textResp(verifyJSON(false, true, false, false, "ok"))
	})
	up := &fakeUploader{}
	p := withDensity(withSkipDense(newDenseProcessor(t, up), true), 300)
	out, _ := run(t, p, md)
	if kindCount(gem, "generate") != 1 || len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") {
		t.Errorf("diagram must be redrawn: gen=%d uploads=%d\n%s", kindCount(gem, "generate"), len(up.calls), out)
	}
	if st := p.LastStats(); st.Replaced != 1 || statDense(st) != 0 {
		t.Errorf("stats = %+v", st)
	}
}

// ③ Verify flags garbled / repeated / cropped text -> retry, then keep original (never pass).
func TestDense_VerifyDefectsExhaustedKeepsOriginal(t *testing.T) {
	cases := map[string]string{
		"garbled_repeated": verifyJSON(false, true, true, false, "repeated words 'tryou to'"),
		"cropped":          verifyJSON(false, true, false, true, "text cropped at right edge"),
		"both":             verifyJSON(false, true, true, true, "garbled and cropped"),
	}
	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			md, _, gen := denseSetup(t, 800, 600)
			gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
				switch r.Kind {
				case "detect":
					return textResp(detectJSON(20, "diagram"))
				case "generate":
					return imageResp(gen)
				}
				return textResp(v) // every verify fails
			})
			up := &fakeUploader{}
			p := withSkipDense(newDenseProcessor(t, up), true)
			out, _ := run(t, p, md)
			if len(up.calls) != 0 || strings.Contains(out, "storage.example.com") {
				t.Errorf("defective output must NOT be published:\n%s", out)
			}
			if n := kindCount(gem, "generate"); n < 2 {
				t.Errorf("expected a retry with feedback, generate=%d", n)
			}
			if st := p.LastStats(); st.FailedVerify != 1 || st.Replaced != 0 {
				t.Errorf("stats = %+v", st)
			}
		})
	}
}

// ③ (b) first verify defective, retry clean -> replaced.
func TestDense_VerifyDefectThenCleanReplaces(t *testing.T) {
	md, _, gen := denseSetup(t, 800, 600)
	newFakeGemini(t, func(n int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectJSON(20, "diagram"))
		case "generate":
			return imageResp(gen)
		}
		if n == 1 {
			return textResp(verifyJSON(false, true, true, false, "garbled"))
		}
		return textResp(verifyJSON(false, true, false, false, "ok"))
	})
	up := &fakeUploader{}
	p := withSkipDense(newDenseProcessor(t, up), true)
	out, _ := run(t, p, md)
	if len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") || p.LastStats().Replaced != 1 {
		t.Errorf("out=%s stats=%+v", out, p.LastStats())
	}
}

// ④ MAX_TOKENS without image -> degraded retry (not identical request) -> success.
func TestDense_MaxTokensDegradesAndSucceeds(t *testing.T) {
	md, _, gen := denseSetup(t, 1600, 900)
	gem := newFakeGemini(t, func(n int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectJSON(15, "diagram"))
		case "generate":
			if n == 1 {
				return finishResp("MAX_TOKENS", "")
			}
			return imageResp(gen)
		}
		return textResp(verifyJSON(false, true, false, false, "ok"))
	})
	up := &fakeUploader{}
	p := withSkipDense(newDenseProcessor(t, up), true)
	out, _ := run(t, p, md)
	gens := gem.of("generate")
	if len(gens) < 2 {
		t.Fatalf("expected retry after MAX_TOKENS, generate=%d", len(gens))
	}
	a, b := gens[0], gens[1]
	if a.Prompt == b.Prompt && a.ImageSize == b.ImageSize && a.BodyBytes == b.BodyBytes {
		t.Errorf("retry after MAX_TOKENS must be degraded (shorter prompt or lower ImageSize), but request was identical: size=%q", a.ImageSize)
	}
	if len(b.Prompt) > len(a.Prompt) {
		t.Errorf("degraded prompt should not be longer: %d > %d", len(b.Prompt), len(a.Prompt))
	}
	if len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") || p.LastStats().Replaced != 1 {
		t.Errorf("should succeed after degrade: out=%s stats=%+v", out, p.LastStats())
	}
}

// ⑤ total per-image retry budget reached -> keep original, bounded calls, fast.
func TestDense_TimeBudgetKeepsOriginal(t *testing.T) {
	md, _, gen := denseSetup(t, 800, 600)
	var gens int32
	gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectJSON(15, "diagram"))
		case "generate":
			atomic.AddInt32(&gens, 1)
			time.Sleep(15 * time.Millisecond) // real elapsed time against a tiny budget
			return imageResp(gen)
		}
		return textResp(verifyJSON(false, true, true, false, "garbled")) // always fail -> would retry
	})
	up := &fakeUploader{}
	p := withRetryBudget(withSkipDense(newDenseProcessor(t, up), true), 5*time.Millisecond)
	start := time.Now()
	out, logs := run(t, p, md)
	if el := time.Since(start); el > 5*time.Second {
		t.Errorf("budget not enforced, took %v", el)
	}
	if len(up.calls) != 0 || strings.Contains(out, "storage.example.com") {
		t.Errorf("original must be kept on budget exhaustion:\n%s", out)
	}
	if n := atomic.LoadInt32(&gens); n > 2 {
		t.Errorf("generate calls = %d, retries should stop after budget", n)
	}
	if st := p.LastStats(); st.Replaced != 0 || st.FailedTotal() != 1 {
		t.Errorf("stats = %+v", st)
	}
	_ = gem
	if !strings.Contains(strings.ToLower(logs), "budget") && !strings.Contains(strings.ToLower(logs), "time") {
		t.Logf("note: log does not mention time budget:\n%s", logs)
	}
}

// ⑥ density skip disabled -> previous behaviour restored (screenshot is redrawn).
func TestDense_SkipDisabledRestoresBehaviour(t *testing.T) {
	md, _, gen := denseSetup(t, 800, 600)
	gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectJSON(400, "terminal_screenshot"))
		case "generate":
			return imageResp(gen)
		}
		return textResp(verifyJSON(false, true, false, false, "ok"))
	})
	up := &fakeUploader{}
	p := withSkipDense(newDenseProcessor(t, up), false)
	out, _ := run(t, p, md)
	if kindCount(gem, "generate") != 1 || len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") {
		t.Errorf("with skip disabled the screenshot must be redrawn: gen=%d\n%s", kindCount(gem, "generate"), out)
	}
	if st := p.LastStats(); statDense(st) != 0 || st.Replaced != 1 {
		t.Errorf("stats = %+v", st)
	}
}

// ⑥ (b) legacy IMAGE_MAX_CHINESE_CHARS cap stays compatible (TooDense) even with skip off.
func TestDense_LegacyCharCapStillWorks(t *testing.T) {
	md, _, gen := denseSetup(t, 800, 600)
	gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectJSON(418, "diagram"))
		case "generate":
			return imageResp(gen)
		}
		return textResp(verifyJSON(false, true, false, false, "ok"))
	})
	p := withSkipDense(newDenseProcessor(t, &fakeUploader{}), false).WithMaxChineseChars(120)
	run(t, p, md)
	if kindCount(gem, "generate") != 0 || p.LastStats().SkippedTooDense != 1 {
		t.Errorf("legacy cap broken: stats=%+v", p.LastStats())
	}
}

// Missing image_type / new verify fields (old-style responses) must not break the pipeline.
func TestDense_BackwardCompatibleResponses(t *testing.T) {
	md, _, gen := denseSetup(t, 800, 600)
	newFakeGemini(t, happy(gen)) // detectChinese / verifyOK without new fields
	up := &fakeUploader{}
	p := withSkipDense(newDenseProcessor(t, up), true)
	out, _ := run(t, p, md)
	if len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") {
		t.Errorf("legacy-shaped responses must still replace:\n%s", out)
	}
}

var _ = images.DefaultMaxChineseChars
