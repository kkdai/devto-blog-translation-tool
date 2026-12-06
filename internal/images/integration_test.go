package images_test

// End-to-end integration tests for the image translation pipeline (issue #15).
//
// Real images.Processor + real gemini.Client, talking to:
//   - an httptest image server (the "CDN"), and
//   - an httptest fake Gemini REST endpoint (injected via GOOGLE_GEMINI_BASE_URL),
//   - a fake Uploader (stands in for GCS).
//
// Only public APIs are used. No API key / network required.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/al03034132/devto-blog-translation-tool/internal/gemini"
	"github.com/al03034132/devto-blog-translation-tool/internal/images"
)

const (
	textModelPath  = "/gemini-4-neon:" // detect / verify
	imageModelPath = "/gemini-3-pro-image:"

	// Hard Gemini inline limit is ~20MB per request; the pipeline must stay well under it.
	maxSafeRequestBytes = 8 * 1024 * 1024
)

// 320x180 lossless WebP (16:9), solid colour.
const webp320x180B64 = "UklGRiQAAABXRUJQVlA4TBgAAAAvP8EsAAdQvHoUuf8BAEX6/58i+p/6/wM="

// ---------- fake Gemini ----------

type gemReq struct {
	Kind      string // detect | generate | verify
	Model     string
	NumImages int
	Prompt    string
	ImageSize string
	Aspect    string
	BodyBytes int
	Images    [][]byte
}

type gemResp struct {
	Status  int
	Headers map[string]string
	Body    string
}

type fakeGemini struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	reqs    []gemReq
	handler func(n int, r gemReq) gemResp // n = 1-based index among requests of the same Kind
}

func newFakeGemini(t *testing.T, h func(n int, r gemReq) gemResp) *fakeGemini {
	t.Helper()
	f := &fakeGemini{t: t, handler: h}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Contents []struct {
				Parts []struct {
					Text       string `json:"text"`
					InlineData *struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"contents"`
			GenerationConfig struct {
				ImageConfig struct {
					ImageSize   string `json:"imageSize"`
					AspectRatio string `json:"aspectRatio"`
				} `json:"imageConfig"`
			} `json:"generationConfig"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("fake gemini: bad request JSON: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		req := gemReq{Model: r.URL.Path, BodyBytes: len(raw)}
		req.ImageSize = body.GenerationConfig.ImageConfig.ImageSize
		req.Aspect = body.GenerationConfig.ImageConfig.AspectRatio
		for _, c := range body.Contents {
			for _, p := range c.Parts {
				if p.Text != "" {
					req.Prompt += p.Text
				}
				if p.InlineData != nil {
					b, _ := base64.StdEncoding.DecodeString(p.InlineData.Data)
					req.Images = append(req.Images, b)
				}
			}
		}
		req.NumImages = len(req.Images)
		switch {
		case strings.Contains(r.URL.Path, imageModelPath):
			req.Kind = "generate"
		case req.NumImages >= 2:
			req.Kind = "verify"
		default:
			req.Kind = "detect"
		}

		f.mu.Lock()
		f.reqs = append(f.reqs, req)
		n := 0
		for _, q := range f.reqs {
			if q.Kind == req.Kind {
				n++
			}
		}
		f.mu.Unlock()

		resp := f.handler(n, req)
		for k, v := range resp.Headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		if resp.Status == 0 {
			resp.Status = 200
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write([]byte(resp.Body))
	}))
	t.Cleanup(f.srv.Close)
	// genai SDK honours this env var; lets the *public* gemini.NewClient hit the fake.
	t.Setenv("GOOGLE_GEMINI_BASE_URL", f.srv.URL)
	return f
}

func (f *fakeGemini) of(kind string) []gemReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []gemReq
	for _, r := range f.reqs {
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeGemini) all() []gemReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]gemReq(nil), f.reqs...)
}

func textResp(s string) gemResp {
	b, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{
		"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": s}}},
		"finishReason": "STOP",
	}}})
	return gemResp{Body: string(b)}
}

func imageResp(data []byte) gemResp {
	b, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{
		"content": map[string]any{"role": "model", "parts": []any{map[string]any{
			"inlineData": map[string]any{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(data)},
		}}},
		"finishReason": "STOP",
	}}})
	return gemResp{Body: string(b)}
}

func finishResp(reason string, text string) gemResp {
	parts := []any{}
	if text != "" {
		parts = append(parts, map[string]any{"text": text})
	}
	b, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{
		"content":      map[string]any{"role": "model", "parts": parts},
		"finishReason": reason,
	}}})
	return gemResp{Body: string(b)}
}

func errResp(status int, hdr map[string]string) gemResp {
	return gemResp{Status: status, Headers: hdr, Body: fmt.Sprintf(`{"error":{"code":%d,"message":"fake %d","status":"ERR"}}`, status, status)}
}

const (
	detectChinese = `{"has_chinese_text": true, "chinese_char_count": 12}`
	verifyOK      = `{"has_chinese_text": false, "preserves_content": true, "reason": "ok"}`
)

// happy is the default handler: detect->Chinese, generate->image, verify->OK.
func happy(out []byte) func(int, gemReq) gemResp {
	return func(_ int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectChinese)
		case "generate":
			return imageResp(out)
		default:
			return textResp(verifyOK)
		}
	}
}

// ---------- fixtures ----------

func pngBytes(t *testing.T, w, h int, uncompressed bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	for y := 0; y < h; y++ {
		row := y * img.Stride
		for x := 0; x < w; x++ {
			off := row + x*4
			pix[off] = uint8(x)
			pix[off+1] = uint8(y)
			pix[off+2] = 128
			pix[off+3] = 255
		}
	}
	var buf bytes.Buffer
	level := png.BestSpeed
	if uncompressed {
		level = png.NoCompression
	}
	enc := png.Encoder{CompressionLevel: level}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type imageServer struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
	uas  []string
}

func newImageServer(t *testing.T, files map[string]struct {
	CT   string
	Data []byte
}) *imageServer {
	t.Helper()
	s := &imageServer{hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		s.uas = append(s.uas, r.UserAgent())
		s.mu.Unlock()
		f, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if f.CT != "" {
			w.Header().Set("Content-Type", f.CT)
		}
		_, _ = w.Write(f.Data)
	}))
	t.Cleanup(s.Close)
	return s
}

type uploadRec struct {
	Name, CT string
	Data     []byte
}

type fakeUploader struct {
	mu    sync.Mutex
	calls []uploadRec
	fail  int // fail first N calls
}

func (u *fakeUploader) Upload(_ context.Context, name string, data []byte, ct string) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.fail > 0 {
		u.fail--
		return "", fmt.Errorf("fake upload failure")
	}
	u.calls = append(u.calls, uploadRec{name, ct, data})
	return "https://storage.example.com/bucket/" + name, nil
}

func newProcessor(t *testing.T, up *fakeUploader) *images.Processor {
	t.Helper()
	c, err := gemini.NewClient(context.Background(), "test-key")
	if err != nil {
		t.Fatalf("gemini.NewClient: %v", err)
	}
	c.SetSleepFunc(func(ctx context.Context, _ time.Duration) error {
		return ctx.Err()
	})
	return images.NewProcessor(c, c, c, up)
}

// captureStdout runs fn and returns what it printed (pipeline logs go to stdout).
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	func() {
		defer func() { os.Stdout = old; _ = w.Close() }()
		fn()
	}()
	return <-done
}

func run(t *testing.T, p *images.Processor, md string) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var out string
	logs := captureStdout(t, func() { out = p.ProcessMarkdown(ctx, 42, md) })
	t.Logf("pipeline log:\n%s", logs)
	return out, logs
}

type file = struct {
	CT   string
	Data []byte
}

// ---------- scenario 1: full success pipeline (PNG + WebP) ----------

func TestIntegration_FullPipeline_PNGAndWebP(t *testing.T) {
	webpData, _ := base64.StdEncoding.DecodeString(webp320x180B64)
	pngData := pngBytes(t, 1600, 900, false) // 16:9
	generated := pngBytes(t, 64, 36, false)

	img := newImageServer(t, map[string]file{
		"/a.png":  {"image/png", pngData},
		"/b.webp": {"image/webp", webpData},
	})
	gem := newFakeGemini(t, happy(generated))
	up := &fakeUploader{}
	p := newProcessor(t, up)

	md := fmt.Sprintf("# T\n\n![a](%s/a.png)\n\ntext\n\n![b](%s/b.webp)\n", img.URL, img.URL)
	out, _ := run(t, p, md)

	if len(up.calls) != 2 {
		t.Fatalf("uploads = %d, want 2", len(up.calls))
	}
	for _, u := range up.calls {
		if !bytes.Equal(u.Data, generated) {
			t.Errorf("uploaded bytes differ from Gemini output (%s)", u.Name)
		}
		if !strings.Contains(out, "https://storage.example.com/bucket/"+u.Name) {
			t.Errorf("markdown missing uploaded URL for %s:\n%s", u.Name, out)
		}
	}
	if strings.Contains(out, img.URL) {
		t.Errorf("original URLs should be fully replaced, got:\n%s", out)
	}
	if !strings.Contains(out, "# T") || !strings.Contains(out, "text") {
		t.Errorf("surrounding markdown corrupted:\n%s", out)
	}

	gens := gem.of("generate")
	if len(gens) != 2 {
		t.Fatalf("generate calls = %d, want 2", len(gens))
	}
	for i, g := range gens {
		if g.Aspect != "16:9" {
			t.Errorf("generate[%d] aspectRatio = %q, want 16:9 (WebP must be detected too)", i, g.Aspect)
		}
		if g.ImageSize == "" {
			t.Errorf("generate[%d] imageSize empty on first attempt", i)
		}
		if g.NumImages != 1 {
			t.Errorf("generate[%d] images = %d, want 1", i, g.NumImages)
		}
	}
	if n := len(gem.of("detect")); n != 2 {
		t.Errorf("detect calls = %d, want 2", n)
	}
	vs := gem.of("verify")
	if len(vs) != 2 {
		t.Fatalf("verify calls = %d, want 2", len(vs))
	}
	for _, v := range vs {
		if v.NumImages != 2 {
			t.Errorf("verify should send original+generated, got %d images", v.NumImages)
		}
	}
	for _, u := range img.uas {
		if u == "" || strings.HasPrefix(u, "Go-http-client") {
			t.Errorf("image download should set a custom User-Agent, got %q", u)
		}
	}
}

// ---------- scenario 2: 429 / 503 backoff ----------

func TestIntegration_RetryOn429And503(t *testing.T) {
	cases := []struct {
		name   string
		status int
		hdr    map[string]string
	}{
		{"429_Retry-After", 429, map[string]string{"Retry-After": "1"}},
		{"503", 503, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pngData := pngBytes(t, 400, 300, false)
			generated := pngBytes(t, 40, 30, false)
			img := newImageServer(t, map[string]file{"/a.png": {"image/png", pngData}})
			base := happy(generated)
			// First call of EACH stage fails transiently, second succeeds.
			gem := newFakeGemini(t, func(n int, r gemReq) gemResp {
				if n == 1 {
					return errResp(tc.status, tc.hdr)
				}
				return base(n, r)
			})
			up := &fakeUploader{}
			p := newProcessor(t, up)

			out, _ := run(t, p, fmt.Sprintf("![a](%s/a.png)", img.URL))

			if len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") {
				t.Fatalf("expected recovery + replacement, uploads=%d out=%q", len(up.calls), out)
			}
			for _, k := range []string{"detect", "generate", "verify"} {
				if n := len(gem.of(k)); n < 2 {
					t.Errorf("%s calls = %d, want >=2 (retry after %d)", k, n, tc.status)
				}
			}
		})
	}
}

func TestIntegration_RetryExhausted_KeepsOriginal(t *testing.T) {
	pngData := pngBytes(t, 400, 300, false)
	img := newImageServer(t, map[string]file{"/a.png": {"image/png", pngData}})
	gem := newFakeGemini(t, func(int, gemReq) gemResp { return errResp(503, nil) })
	up := &fakeUploader{}
	p := newProcessor(t, up)
	md := fmt.Sprintf("![a](%s/a.png)", img.URL)

	out, _ := run(t, p, md)

	if out != md {
		t.Errorf("persistent 503 must keep original markdown, got %q", out)
	}
	if len(up.calls) != 0 {
		t.Errorf("no upload expected, got %d", len(up.calls))
	}
	if n := len(gem.all()); n < 2 || n > 6 {
		t.Errorf("retries should be bounded (2..6 requests), got %d", n)
	}
}

// ---------- scenario 3: safety / text-only responses keep original ----------

func TestIntegration_SafetyAndTextOnly_KeepOriginal(t *testing.T) {
	cases := []struct {
		name     string
		resp     gemResp
		wantInfo []string // any of these must appear in the log
	}{
		{"IMAGE_SAFETY", finishResp("IMAGE_SAFETY", ""), []string{"IMAGE_SAFETY"}},
		{"SAFETY", finishResp("SAFETY", ""), []string{"SAFETY"}},
		{"text only", textResp("Sorry, I cannot draw this image because of policy."), []string{"cannot draw", "policy", "text"}},
		{"no candidates + block", gemResp{Body: `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`}, []string{"PROHIBITED_CONTENT"}},
		{"empty candidates", gemResp{Body: `{"candidates":[]}`}, []string{"no image", "candidate", "empty"}},
		{"null candidate", gemResp{Body: `{"candidates":[null]}`}, []string{"no image", "candidate", "nil", "null"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pngData := pngBytes(t, 400, 300, false)
			img := newImageServer(t, map[string]file{"/a.png": {"image/png", pngData}})
			newFakeGemini(t, func(_ int, r gemReq) gemResp {
				switch r.Kind {
				case "detect":
					return textResp(detectChinese)
				case "generate":
					return tc.resp
				}
				t.Errorf("verify must not run when generation yielded no image")
				return textResp(verifyOK)
			})
			up := &fakeUploader{}
			p := newProcessor(t, up)
			md := fmt.Sprintf("before ![a](%s/a.png) after", img.URL)

			var out, logs string
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("PANIC on %s response: %v", tc.name, r)
					}
				}()
				out, logs = run(t, p, md)
			}()

			if out != md {
				t.Errorf("must keep original, got %q", out)
			}
			if len(up.calls) != 0 {
				t.Errorf("must not upload, got %d", len(up.calls))
			}
			lower := strings.ToLower(logs)
			found := false
			for _, w := range tc.wantInfo {
				if strings.Contains(lower, strings.ToLower(w)) {
					found = true
				}
			}
			if !found {
				t.Errorf("log should explain the reason (one of %v):\n%s", tc.wantInfo, logs)
			}
		})
	}
}

// Detect JSON garbage must surface as an error, not silently "no Chinese".
func TestIntegration_DetectGarbageJSON_NotSilentlySkipped(t *testing.T) {
	pngData := pngBytes(t, 400, 300, false)
	img := newImageServer(t, map[string]file{"/a.png": {"image/png", pngData}})
	newFakeGemini(t, func(_ int, r gemReq) gemResp {
		return textResp(`{"has_chinese_text": tr`) // truncated
	})
	up := &fakeUploader{}
	p := newProcessor(t, up)
	md := fmt.Sprintf("![a](%s/a.png)", img.URL)
	out, logs := run(t, p, md)
	if out != md {
		t.Errorf("must keep original, got %q", out)
	}
	if strings.Contains(logs, "no Chinese text") {
		t.Errorf("truncated detect JSON must be reported as a failure, not 'no Chinese text':\n%s", logs)
	}
}

// ---------- scenario 4: 2K -> 1K degradation ----------

func TestIntegration_ImageSizeDowngrade(t *testing.T) {
	pngData := pngBytes(t, 1600, 900, false)
	generated := pngBytes(t, 64, 36, false)
	img := newImageServer(t, map[string]file{"/a.png": {"image/png", pngData}})
	base := happy(generated)
	gem := newFakeGemini(t, func(n int, r gemReq) gemResp {
		if r.Kind == "generate" && (r.ImageSize == "2K" || r.ImageSize == "4K") {
			return errResp(500, nil)
		}
		return base(n, r)
	})
	up := &fakeUploader{}
	p := newProcessor(t, up)

	out, _ := run(t, p, fmt.Sprintf("![a](%s/a.png)", img.URL))

	if len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") {
		t.Fatalf("degraded retry should succeed; uploads=%d out=%q", len(up.calls), out)
	}
	gens := gem.of("generate")
	if len(gens) < 2 {
		t.Fatalf("generate calls = %d, want >=2", len(gens))
	}
	last := gens[len(gens)-1]
	if last.ImageSize == "2K" || last.ImageSize == "4K" {
		t.Errorf("final successful attempt still used %q; expected 1K or omitted", last.ImageSize)
	}
	if last.Aspect != "16:9" {
		t.Errorf("aspect ratio lost on downgrade retry: %q", last.Aspect)
	}
}

// ---------- scenario 5: verification feedback retry ----------

func TestIntegration_VerifyFeedbackRetry(t *testing.T) {
	pngData := pngBytes(t, 800, 600, false)
	first := pngBytes(t, 50, 50, false)
	second := pngBytes(t, 60, 60, false)
	img := newImageServer(t, map[string]file{"/a.png": {"image/png", pngData}})
	const reason = "footer label 還有中文 not translated"
	gem := newFakeGemini(t, func(n int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectChinese)
		case "generate":
			if n == 1 {
				return imageResp(first)
			}
			return imageResp(second)
		default:
			if n == 1 {
				return textResp(`{"has_chinese_text": true, "preserves_content": true, "reason": "` + reason + `"}`)
			}
			return textResp(verifyOK)
		}
	})
	up := &fakeUploader{}
	p := newProcessor(t, up)

	out, _ := run(t, p, fmt.Sprintf("![a](%s/a.png)", img.URL))

	gens := gem.of("generate")
	if len(gens) != 2 {
		t.Fatalf("generate calls = %d, want exactly 2 (1 retry)", len(gens))
	}
	if !strings.Contains(gens[1].Prompt, reason) {
		t.Errorf("2nd generate prompt must carry verification reason %q, got:\n%s", reason, gens[1].Prompt)
	}
	if strings.Contains(gens[0].Prompt, reason) {
		t.Errorf("1st generate prompt must not carry feedback")
	}
	if len(gem.of("verify")) != 2 {
		t.Errorf("verify calls = %d, want 2", len(gem.of("verify")))
	}
	if len(up.calls) != 1 || !bytes.Equal(up.calls[0].Data, second) {
		t.Fatalf("expected upload of the SECOND generated image; uploads=%d", len(up.calls))
	}
	if !strings.Contains(out, "storage.example.com") {
		t.Errorf("markdown not replaced: %q", out)
	}
}

func TestIntegration_VerifyFailsTwice_KeepsOriginal(t *testing.T) {
	pngData := pngBytes(t, 800, 600, false)
	img := newImageServer(t, map[string]file{"/a.png": {"image/png", pngData}})
	gem := newFakeGemini(t, func(_ int, r gemReq) gemResp {
		switch r.Kind {
		case "detect":
			return textResp(detectChinese)
		case "generate":
			return imageResp(pngBytes(t, 50, 50, false))
		}
		return textResp(`{"has_chinese_text": false, "preserves_content": false, "reason": "missing legend"}`)
	})
	up := &fakeUploader{}
	p := newProcessor(t, up)
	md := fmt.Sprintf("![a](%s/a.png)", img.URL)

	out, _ := run(t, p, md)

	if out != md || len(up.calls) != 0 {
		t.Errorf("after failed retry original must be kept; out=%q uploads=%d", out, len(up.calls))
	}
	if n := len(gem.of("generate")); n != 2 {
		t.Errorf("generate calls = %d, want exactly 2 (1 feedback retry only)", n)
	}
}

// ---------- scenario 6: large image preprocessing / payload control ----------

func TestIntegration_LargeImagePayloadControlled(t *testing.T) {
	big := pngBytes(t, 2400, 1600, true) // uncompressed PNG, ~15MB
	if len(big) < 10*1024*1024 {
		t.Fatalf("fixture too small (%d bytes) to be meaningful", len(big))
	}
	t.Logf("source image: %d bytes", len(big))
	// Gemini's "generated" 2K image is also large-ish; Verify sends original + generated.
	generatedBig := pngBytes(t, 1500, 1000, true)

	img := newImageServer(t, map[string]file{"/big.png": {"image/png", big}})
	gem := newFakeGemini(t, happy(generatedBig))
	up := &fakeUploader{}
	p := newProcessor(t, up).WithMaxBytes(20 * 1024 * 1024)

	out, _ := run(t, p, fmt.Sprintf("![a](%s/big.png)", img.URL))

	reqs := gem.all()
	if len(reqs) < 3 {
		t.Fatalf("expected detect/generate/verify, got %d requests", len(reqs))
	}
	for _, r := range reqs {
		t.Logf("%-8s body=%d bytes images=%d", r.Kind, r.BodyBytes, r.NumImages)
		if r.BodyBytes > maxSafeRequestBytes {
			t.Errorf("%s request body %d bytes exceeds safe limit %d", r.Kind, r.BodyBytes, maxSafeRequestBytes)
		}
		for i, b := range r.Images {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(b)); err == nil {
				t.Logf("  img[%d]: %dx%d, %d bytes", i, cfg.Width, cfg.Height, len(b))
			}
		}
	}
	if len(up.calls) != 1 || !strings.Contains(out, "storage.example.com") {
		t.Errorf("large image should still be translated and replaced; uploads=%d out=%q", len(up.calls), out)
	}
	// Aspect ratio must come from the ORIGINAL (2800x1800 ~ 3:2), not be lost by resizing.
	for _, g := range gem.of("generate") {
		if g.Aspect != "3:2" {
			t.Errorf("aspectRatio after preprocessing = %q, want 3:2", g.Aspect)
		}
	}
}

// ---------- download robustness (issue P1 #5) ----------

func TestIntegration_DownloadContentTypeFallbackAndSkips(t *testing.T) {
	pngData := pngBytes(t, 400, 300, false)
	generated := pngBytes(t, 40, 30, false)
	img := newImageServer(t, map[string]file{
		"/octet.png": {"application/octet-stream", pngData},
		"/nohdr.png": {"", pngData},
		"/v.svg":     {"image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)},
		"/a.gif":     {"image/gif", []byte("GIF89a")},
	})
	newFakeGemini(t, happy(generated))
	up := &fakeUploader{}
	p := newProcessor(t, up)

	md := fmt.Sprintf("![1](%[1]s/octet.png)\n![2](%[1]s/nohdr.png)\n![3](%[1]s/v.svg)\n![4](%[1]s/a.gif)\n", img.URL)
	out, logs := run(t, p, md)

	if !strings.Contains(out, "![3]("+img.URL+"/v.svg)") || !strings.Contains(out, "![4]("+img.URL+"/a.gif)") {
		t.Errorf("SVG/GIF must be left untouched:\n%s", out)
	}
	if strings.Contains(out, img.URL+"/octet.png") || strings.Contains(out, img.URL+"/nohdr.png") {
		t.Errorf("octet-stream / missing Content-Type PNGs should be sniffed and replaced:\n%s", out)
	}
	if strings.Contains(logs, "download failed") && strings.Contains(logs, "svg") {
		t.Errorf("SVG should be gracefully skipped, not reported as download failure:\n%s", logs)
	}
}

// ---------- robustness: upload failure & per-image isolation ----------

func TestIntegration_UploadFailure_DoesNotAffectOtherImages(t *testing.T) {
	pngData := pngBytes(t, 400, 300, false)
	generated := pngBytes(t, 40, 30, false)
	img := newImageServer(t, map[string]file{
		"/1.png": {"image/png", pngData},
		"/2.png": {"image/png", pngData},
	})
	newFakeGemini(t, happy(generated))
	up := &fakeUploader{fail: 1}
	p := newProcessor(t, up)

	out, _ := run(t, p, fmt.Sprintf("![1](%[1]s/1.png)\n![2](%[1]s/2.png)", img.URL))

	// Exactly one image is replaced (the other either kept after upload failure, or retried OK).
	replaced := strings.Count(out, "storage.example.com")
	if replaced < 1 {
		t.Errorf("one failing upload must not block the other image:\n%s", out)
	}
}
