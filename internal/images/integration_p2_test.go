package images_test

// P2 integration tests (issue #15 items 8/9): bounded concurrency, GCS cache,
// upload retry. Reuses fake Gemini / image server helpers from integration_test.go.
//
// API assumptions (adapt in the adapter block below if coder's names differ):
//   Processor.WithConcurrency(int), Processor.WithCache(bool),
//   Processor.WithSleepFunc(func(ctx, d) error), Stats.SkippedCached,
//   optional interface images.ObjectChecker implemented by the Uploader.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/al03034132/devto-blog-translation-tool/internal/gemini"
	"github.com/al03034132/devto-blog-translation-tool/internal/images"
)

// ---------- adapter block (single place to fix API drift) ----------

func withConcurrency(p *images.Processor, n int) *images.Processor { return p.WithConcurrency(n) }
func withCache(p *images.Processor, on bool) *images.Processor     { return p.WithCacheEnabled(on) }
func withNoSleep(p *images.Processor) *images.Processor {
	return p.WithSleepFunc(func(ctx context.Context, _ time.Duration) error { return ctx.Err() })
}

// ---------- fakes ----------

// p2Uploader is an Uploader + ObjectChecker with call accounting.
type p2Uploader struct {
	mu       sync.Mutex
	existing map[string]bool // objectName -> exists
	attempts int
	failN    int // fail the first N Upload attempts (global)
	uploaded []string
	checks   []string
}

func (u *p2Uploader) Upload(_ context.Context, name string, _ []byte, _ string) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.attempts++
	if u.failN > 0 {
		u.failN--
		return "", fmt.Errorf("fake upload failure")
	}
	u.uploaded = append(u.uploaded, name)
	return "https://storage.example.com/bucket/" + name, nil
}

func (u *p2Uploader) Exists(_ context.Context, name string) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checks = append(u.checks, name)
	return u.existing[name], nil
}

func (u *p2Uploader) PublicURL(name string) string {
	return "https://storage.example.com/bucket/" + name
}

func newP2Processor(t *testing.T, up images.Uploader) *images.Processor {
	t.Helper()
	c, err := gemini.NewClient(context.Background(), "test-key")
	if err != nil {
		t.Fatalf("gemini.NewClient: %v", err)
	}
	c.SetSleepFunc(func(ctx context.Context, _ time.Duration) error { return ctx.Err() })
	return withNoSleep(images.NewProcessor(c, c, c, up)).WithRateLimit(0)
}

// distinct PNG per index so the fake Gemini can tell which image a request is for.
func multiImageServer(t *testing.T, n int) (*imageServer, [][]byte, string) {
	t.Helper()
	files := map[string]file{}
	datas := make([][]byte, n)
	var md strings.Builder
	var base string
	for i := 0; i < n; i++ {
		datas[i] = pngBytes(t, 200+i*10, 150, false)
		files[fmt.Sprintf("/%d.png", i)] = file{"image/png", datas[i]}
	}
	srv := newImageServer(t, files)
	base = srv.URL
	for i := 0; i < n; i++ {
		fmt.Fprintf(&md, "para %d\n\n![img%d](%s/%d.png)\n\n", i, i, base, i)
	}
	return srv, datas, md.String()
}

func imgIndex(datas [][]byte, r gemReq) int {
	if len(r.Images) == 0 {
		return -1
	}
	for i, d := range datas {
		if string(d) == string(r.Images[0]) {
			return i
		}
	}
	return -1
}

// ---------- ① concurrency ----------

func TestP2_Concurrency_SameResultAsSequential_AndBounded(t *testing.T) {
	const nImgs = 8
	_, _, md := multiImageServer(t, nImgs)
	generated := pngBytes(t, 40, 30, false)

	var inflight, maxInflight int32
	handler := func(_ int, r gemReq) gemResp {
		cur := atomic.AddInt32(&inflight, 1)
		for {
			m := atomic.LoadInt32(&maxInflight)
			if cur <= m || atomic.CompareAndSwapInt32(&maxInflight, m, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		atomic.AddInt32(&inflight, -1)
		return happy(generated)(0, r)
	}

	// baseline: sequential
	newFakeGemini(t, handler)
	seqUp := &p2Uploader{}
	seqOut, _ := run(t, withConcurrency(newP2Processor(t, seqUp), 1), md)
	if got := atomic.LoadInt32(&maxInflight); got > 1 {
		t.Fatalf("concurrency=1 must be sequential, max in-flight = %d", got)
	}

	for _, n := range []int{2, 3} {
		atomic.StoreInt32(&maxInflight, 0)
		newFakeGemini(t, handler)
		up := &p2Uploader{}
		p := withConcurrency(newP2Processor(t, up), n)
		out, logs := run(t, p, md)

		if out != seqOut {
			t.Errorf("concurrency=%d output differs from sequential\n--- seq ---\n%s\n--- got ---\n%s", n, seqOut, out)
		}
		if got := int(atomic.LoadInt32(&maxInflight)); got > n {
			t.Errorf("concurrency=%d but max in-flight Gemini calls = %d", n, got)
		}
		if got := int(atomic.LoadInt32(&maxInflight)); got < 2 {
			t.Errorf("concurrency=%d expected real parallelism, max in-flight = %d", n, got)
		}
		st := p.LastStats()
		if st.Total != nImgs || st.Replaced != nImgs {
			t.Errorf("stats = %+v, want total=replaced=%d", st, nImgs)
		}
		if strings.Count(out, "storage.example.com") != nImgs {
			t.Errorf("expected %d replaced URLs:\n%s", nImgs, out)
		}
		// each log line must stay readable: every image's number appears on a line
		for i := 1; i <= nImgs; i++ {
			if !strings.Contains(logs, fmt.Sprintf("Image %d/%d", i, nImgs)) {
				t.Errorf("log missing prefix for image %d/%d", i, nImgs)
			}
		}
	}
}

func TestP2_Concurrency_OneFailureDoesNotAffectOthers(t *testing.T) {
	const nImgs = 6
	_, datas, md := multiImageServer(t, nImgs)
	generated := pngBytes(t, 40, 30, false)
	const bad = 2

	newFakeGemini(t, func(n int, r gemReq) gemResp {
		if r.Kind == "detect" && imgIndex(datas, r) == bad {
			return textResp("garbage-not-json")
		}
		return happy(generated)(n, r)
	})
	up := &p2Uploader{}
	p := withConcurrency(newP2Processor(t, up), 3)
	out, _ := run(t, p, md)

	st := p.LastStats()
	if st.Replaced != nImgs-1 || st.FailedDetect != 1 {
		t.Errorf("stats = %+v, want replaced=%d failedDetect=1", st, nImgs-1)
	}
	if strings.Count(out, "storage.example.com") != nImgs-1 {
		t.Errorf("want %d replaced URLs:\n%s", nImgs-1, out)
	}
	// the failed one keeps its original URL, in its original position
	lines := strings.Split(out, "\n")
	for _, l := range lines {
		if strings.Contains(l, "![img2]") && !strings.Contains(l, "127.0.0.1") {
			t.Errorf("failed image must keep original URL, got %q", l)
		}
		if strings.Contains(l, "![img3]") && !strings.Contains(l, "storage.example.com") {
			t.Errorf("image after the failed one must still be replaced, got %q", l)
		}
	}
}

func TestP2_Concurrency_ContextCancelAborts(t *testing.T) {
	_, _, md := multiImageServer(t, 6)
	generated := pngBytes(t, 40, 30, false)
	release := make(chan struct{})
	newFakeGemini(t, func(n int, r gemReq) gemResp {
		<-release
		return happy(generated)(n, r)
	})
	p := withConcurrency(newP2Processor(t, &p2Uploader{}), 2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = p.ProcessMarkdown(ctx, 42, md); close(done) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	close(release)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("ProcessMarkdown did not return after context cancel")
	}
}

// ---------- ② cache ----------

func TestP2_Cache_HitSkipsGemini(t *testing.T) {
	const nImgs = 3
	srv, datas, md := multiImageServer(t, nImgs)
	_ = datas
	gem := newFakeGemini(t, happy(pngBytes(t, 40, 30, false)))

	up := &p2Uploader{existing: map[string]bool{}}
	// image 0 and 2 are already in the bucket
	for _, i := range []int{0, 2} {
		up.existing[images.BuildObjectName(42, fmt.Sprintf("%s/%d.png", srv.URL, i), "image/png")] = true
	}
	p := withCache(newP2Processor(t, up), true)
	out, _ := run(t, p, md)

	if got := len(gem.all()); got == 0 || len(gem.of("detect")) != 1 {
		t.Errorf("only the uncached image should reach Gemini; detect calls = %d, total = %d", len(gem.of("detect")), got)
	}
	if len(up.uploaded) != 1 {
		t.Errorf("only uncached image uploaded, got %v", up.uploaded)
	}
	st := p.LastStats()
	if st.SkippedCached != 2 || st.Replaced != 1 {
		t.Errorf("stats = %+v, want SkippedCached=2 Replaced=1", st)
	}
	if strings.Count(out, "storage.example.com") != nImgs {
		t.Errorf("cached URLs must be reused in output:\n%s", out)
	}
	for i := 0; i < nImgs; i++ {
		name := images.BuildObjectName(42, fmt.Sprintf("%s/%d.png", srv.URL, i), "image/png")
		if !strings.Contains(out, name) {
			t.Errorf("output missing object %s:\n%s", name, out)
		}
	}
}

func TestP2_Cache_HitSkipsDownloadOrAtLeastGemini_Concurrent(t *testing.T) {
	_, _, md := multiImageServer(t, 4)
	gem := newFakeGemini(t, happy(pngBytes(t, 40, 30, false)))
	up := &p2Uploader{existing: map[string]bool{}}
	// everything cached (any name)
	allCached := &cachedAll{p2Uploader: up}
	p := withConcurrency(withCache(newP2Processor(t, allCached), true), 3)
	out, _ := run(t, p, md)
	if n := len(gem.all()); n != 0 {
		t.Errorf("fully cached article must make 0 Gemini calls, got %d", n)
	}
	if p.LastStats().SkippedCached != 4 || strings.Count(out, "storage.example.com") != 4 {
		t.Errorf("stats=%+v out=%s", p.LastStats(), out)
	}
}

type cachedAll struct{ *p2Uploader }

func (c *cachedAll) Exists(context.Context, string) (bool, error) { return true, nil }

func TestP2_Cache_DisabledProcessesNormally(t *testing.T) {
	srv, _, md := multiImageServer(t, 2)
	gem := newFakeGemini(t, happy(pngBytes(t, 40, 30, false)))
	up := &p2Uploader{existing: map[string]bool{}}
	for i := 0; i < 2; i++ {
		up.existing[images.BuildObjectName(42, fmt.Sprintf("%s/%d.png", srv.URL, i), "image/png")] = true
	}
	p := withCache(newP2Processor(t, up), false)
	_, _ = run(t, p, md)
	if len(gem.of("detect")) != 2 || len(up.uploaded) != 2 {
		t.Errorf("cache off: want 2 detects & 2 uploads, got detect=%d uploads=%d", len(gem.of("detect")), len(up.uploaded))
	}
	if len(up.checks) != 0 {
		t.Errorf("cache off must not call Exists, got %v", up.checks)
	}
	if p.LastStats().SkippedCached != 0 {
		t.Errorf("stats = %+v", p.LastStats())
	}
}

// Uploader without ObjectChecker: cache silently inactive.
func TestP2_Cache_UploaderWithoutCheckerStillWorks(t *testing.T) {
	_, _, md := multiImageServer(t, 2)
	newFakeGemini(t, happy(pngBytes(t, 40, 30, false)))
	up := &fakeUploader{}
	p := withCache(newP2Processor(t, up), true)
	out, _ := run(t, p, md)
	if strings.Count(out, "storage.example.com") != 2 {
		t.Errorf("out=%s", out)
	}
}

// ---------- ③ upload retry ----------

func TestP2_UploadRetry_SucceedsAfterTransientFailures(t *testing.T) {
	_, _, md := multiImageServer(t, 1)
	newFakeGemini(t, happy(pngBytes(t, 40, 30, false)))
	up := &p2Uploader{failN: 2}
	p := newP2Processor(t, up)
	out, _ := run(t, p, md)
	if up.attempts != 3 {
		t.Errorf("upload attempts = %d, want 3 (2 failures + success)", up.attempts)
	}
	if !strings.Contains(out, "storage.example.com") || p.LastStats().Replaced != 1 || p.LastStats().FailedUpload != 0 {
		t.Errorf("stats=%+v out=%s", p.LastStats(), out)
	}
}

func TestP2_UploadRetry_ExhaustedKeepsOriginal(t *testing.T) {
	_, _, md := multiImageServer(t, 1)
	newFakeGemini(t, happy(pngBytes(t, 40, 30, false)))
	up := &p2Uploader{failN: 100}
	p := newP2Processor(t, up)
	out, _ := run(t, p, md)
	if up.attempts < 2 || up.attempts > 3 {
		t.Errorf("upload attempts = %d, want bounded retries (max 3)", up.attempts)
	}
	if strings.Contains(out, "storage.example.com") {
		t.Errorf("exhausted retries must keep the original image:\n%s", out)
	}
	st := p.LastStats()
	if st.FailedUpload != 1 || st.Replaced != 0 {
		t.Errorf("stats = %+v", st)
	}
}

// ---------- ProcessTranslatedMarkdown (real processor) ----------

func TestP2_ProcessTranslated_AlteredURLAndMismatch(t *testing.T) {
	srv, _, md := multiImageServer(t, 2)
	newFakeGemini(t, happy(pngBytes(t, 40, 30, false)))
	u0, u1 := srv.URL+"/0.png", srv.URL+"/1.png"

	t.Run("model altered URL replaced by position", func(t *testing.T) {
		p := newP2Processor(t, &p2Uploader{})
		translated := fmt.Sprintf("![a](%s?x=1)\n\ntext\n\n![b](%s)", u0, u1)
		var out string
		captureStdout(t, func() { out = p.ProcessTranslatedMarkdown(context.Background(), 42, md, translated) })
		if strings.Count(out, "storage.example.com") != 2 || strings.Contains(out, srv.URL) {
			t.Errorf("out=%s", out)
		}
	})
	t.Run("count mismatch keeps originals", func(t *testing.T) {
		p := newP2Processor(t, &p2Uploader{})
		translated := fmt.Sprintf("![a](%s)\n\ntext", u0)
		var out string
		captureStdout(t, func() { out = p.ProcessTranslatedMarkdown(context.Background(), 42, md, translated) })
		if strings.Contains(out, "storage.example.com") || !strings.Contains(out, u0) {
			t.Errorf("out=%s", out)
		}
	})
}
