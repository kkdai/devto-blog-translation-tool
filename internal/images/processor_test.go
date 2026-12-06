package images

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/al03034132/devto-blog-translation-tool/internal/gemini"
)

type mockDetector struct {
	fn func(ctx context.Context, imageData []byte, mimeType string) (gemini.Detection, error)
}

func (m *mockDetector) DetectChineseText(ctx context.Context, imageData []byte, mimeType string) (gemini.Detection, error) {
	return m.fn(ctx, imageData, mimeType)
}

type mockTranslator struct {
	fn func(ctx context.Context, imageData []byte, mimeType string) ([]byte, string, error)
}

func (m *mockTranslator) TranslateImage(ctx context.Context, imageData []byte, mimeType string) ([]byte, string, error) {
	return m.fn(ctx, imageData, mimeType)
}

type mockFeedbackTranslator struct {
	fn         func(ctx context.Context, imageData []byte, mimeType string) ([]byte, string, error)
	feedbackFn func(ctx context.Context, imageData []byte, mimeType string, feedback string) ([]byte, string, error)
}

func (m *mockFeedbackTranslator) TranslateImage(ctx context.Context, imageData []byte, mimeType string) ([]byte, string, error) {
	return m.fn(ctx, imageData, mimeType)
}

func (m *mockFeedbackTranslator) TranslateImageWithFeedback(ctx context.Context, imageData []byte, mimeType string, feedback string) ([]byte, string, error) {
	return m.feedbackFn(ctx, imageData, mimeType, feedback)
}

func encodeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatalf("failed to encode png: %v", err)
	}
	return buf.Bytes()
}

type mockVerifier struct {
	fn func(ctx context.Context, original []byte, originalMIME string, generated []byte, generatedMIME string) (gemini.Verification, error)
}

func (m *mockVerifier) VerifyTranslatedImage(ctx context.Context, original []byte, originalMIME string, generated []byte, generatedMIME string) (gemini.Verification, error) {
	return m.fn(ctx, original, originalMIME, generated, generatedMIME)
}

type mockUploader struct {
	fn func(ctx context.Context, objectName string, data []byte, contentType string) (string, error)
}

func (m *mockUploader) Upload(ctx context.Context, objectName string, data []byte, contentType string) (string, error) {
	return m.fn(ctx, objectName, data, contentType)
}

func TestProcessor_ProcessMarkdown(t *testing.T) {
	fakePNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	fakeGIF := []byte("GIF89a")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chinese.png", "/english.png", "/fail-gen.png", "/dense.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(fakePNG)
		case "/anim.gif":
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(fakeGIF)
		case "/not-image.txt":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("hello"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Run("replaces image when verification passes", func(t *testing.T) {
		var uploadedObject, uploadedContentType string
		detectCalls := 0
		translateCalls := 0
		verifyCalls := 0

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalls++
				return gemini.Detection{HasChinese: true, ChineseChars: 20}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				translateCalls++
				return []byte("english-image-bytes"), "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, orig []byte, origMIME string, gen []byte, genMIME string) (gemini.Verification, error) {
				verifyCalls++
				if len(orig) == 0 || origMIME != "image/png" || string(gen) != "english-image-bytes" || genMIME != "image/png" {
					t.Errorf("unexpected VerifyTranslatedImage args: origLen=%d origMIME=%q gen=%q genMIME=%q", len(orig), origMIME, string(gen), genMIME)
				}
				return gemini.Verification{HasChineseText: false, PreservesContent: true, Reason: "ok"}, nil
			}},
			&mockUploader{fn: func(_ context.Context, objectName string, _ []byte, contentType string) (string, error) {
				uploadedObject = objectName
				uploadedContentType = contentType
				return "https://storage.googleapis.com/test-bucket/" + objectName, nil
			}},
		).WithHTTPClient(server.Client())

		imgURL := server.URL + "/chinese.png"
		md := "Here is an image:\n![arch](" + imgURL + ")\nAnd again: <img src=\"" + imgURL + "\">"
		got := proc.ProcessMarkdown(context.Background(), 12345, md)

		if detectCalls != 1 {
			t.Errorf("expected 1 detect call for duplicate URL, got %d", detectCalls)
		}
		if translateCalls != 1 {
			t.Errorf("expected 1 translate call, got %d", translateCalls)
		}
		if verifyCalls != 1 {
			t.Errorf("expected 1 verify call, got %d", verifyCalls)
		}
		if !strings.HasPrefix(uploadedObject, "devto-images/12345/") || !strings.HasSuffix(uploadedObject, "-en.png") {
			t.Errorf("unexpected object name: %q", uploadedObject)
		}
		if uploadedContentType != "image/png" {
			t.Errorf("unexpected content type: %q", uploadedContentType)
		}
		expectedURL := "https://storage.googleapis.com/test-bucket/" + uploadedObject
		want := "Here is an image:\n![arch](" + expectedURL + ")\nAnd again: <img src=\"" + expectedURL + "\">"
		if got != want {
			t.Errorf("ProcessMarkdown() =\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("keeps original image and skips upload when generated image still has Chinese text", func(t *testing.T) {
		detectCalls := 0
		translateCalls := 0
		verifyCalls := 0
		uploadCalled := false

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalls++
				return gemini.Detection{HasChinese: true, ChineseChars: 15}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				translateCalls++
				return []byte("garbled-image-bytes"), "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				verifyCalls++
				return gemini.Verification{HasChineseText: true, PreservesContent: true, Reason: "Chinese text remains"}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalled = true
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![arch](" + server.URL + "/chinese.png)"
		got := proc.ProcessMarkdown(context.Background(), 42, md)

		if got != md {
			t.Errorf("expected original markdown preserved, got %q", got)
		}
		if detectCalls != 1 {
			t.Errorf("expected 1 detect call, got %d", detectCalls)
		}
		if translateCalls != 2 {
			t.Errorf("expected 2 translate calls (initial + 1 feedback retry), got %d", translateCalls)
		}
		if verifyCalls != 2 {
			t.Errorf("expected 2 verify calls (initial + 1 retry), got %d", verifyCalls)
		}
		if uploadCalled {
			t.Error("expected Upload not to be called when verification detects Chinese text")
		}
		if stats := proc.LastStats(); stats.FailedVerify != 1 {
			t.Errorf("expected FailedVerify=1, got %+v", stats)
		}
	})

	t.Run("keeps original image and skips upload when generated image loses content", func(t *testing.T) {
		verifyCalls := 0
		uploadCalled := false

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 12}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return []byte("cropped-image-bytes"), "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				verifyCalls++
				return gemini.Verification{HasChineseText: false, PreservesContent: false, Reason: "missing dialog panel"}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalled = true
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![arch](" + server.URL + "/chinese.png)"
		got := proc.ProcessMarkdown(context.Background(), 42, md)

		if got != md {
			t.Errorf("expected original markdown preserved when content is lost, got %q", got)
		}
		if verifyCalls != 2 {
			t.Errorf("expected 2 verify calls (initial + 1 retry), got %d", verifyCalls)
		}
		if uploadCalled {
			t.Error("expected Upload not to be called when generated image loses content")
		}
	})

	t.Run("keeps original image when post-generation verification errors", func(t *testing.T) {
		uploadCalled := false

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 10}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return []byte("english-image-bytes"), "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{}, errors.New("verify timeout")
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalled = true
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![arch](" + server.URL + "/chinese.png)"
		got := proc.ProcessMarkdown(context.Background(), 42, md)

		if got != md {
			t.Errorf("expected original markdown preserved on verification error, got %q", got)
		}
		if uploadCalled {
			t.Error("expected Upload not to be called when verification errors")
		}
	})

	t.Run("skips image when Chinese character count exceeds threshold", func(t *testing.T) {
		translateCalled := false
		uploadCalled := false

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 80}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				translateCalled = true
				return nil, "", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{HasChineseText: false, PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalled = true
				return "", nil
			}},
		).WithHTTPClient(server.Client()).WithMaxChineseChars(50)

		md := "![dense](" + server.URL + "/dense.png)"
		got := proc.ProcessMarkdown(context.Background(), 42, md)

		if got != md {
			t.Errorf("expected markdown unchanged for text-dense image, got %q", got)
		}
		if translateCalled {
			t.Error("expected TranslateImage not to be called for text-dense image")
		}
		if uploadCalled {
			t.Error("expected Upload not to be called for text-dense image")
		}
	})

	t.Run("keeps image unchanged when no Chinese text", func(t *testing.T) {
		translateCalled := false
		uploadCalled := false

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: false, ChineseChars: 0}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				translateCalled = true
				return nil, "", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{HasChineseText: false, PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalled = true
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![eng](" + server.URL + "/english.png)"
		got := proc.ProcessMarkdown(context.Background(), 42, md)

		if got != md {
			t.Errorf("expected markdown unchanged, got %q", got)
		}
		if translateCalled {
			t.Error("expected TranslateImage not to be called")
		}
		if uploadCalled {
			t.Error("expected Upload not to be called")
		}
	})

	t.Run("keeps original image when generation fails", func(t *testing.T) {
		uploadCalled := false

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 10}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return nil, "", errors.New("quota exceeded")
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{HasChineseText: false, PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalled = true
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![fail](" + server.URL + "/fail-gen.png)"
		got := proc.ProcessMarkdown(context.Background(), 42, md)

		if got != md {
			t.Errorf("expected original markdown preserved on failure, got %q", got)
		}
		if uploadCalled {
			t.Error("expected Upload not to be called when generation fails")
		}
	})

	t.Run("skips GIF and non-image responses without failing", func(t *testing.T) {
		detectCalled := false
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalled = true
				return gemini.Detection{HasChinese: true, ChineseChars: 5}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return nil, "", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{HasChineseText: false, PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![g](" + server.URL + "/anim.gif) ![t](" + server.URL + "/not-image.txt)"
		got := proc.ProcessMarkdown(context.Background(), 42, md)

		if got != md {
			t.Errorf("expected markdown unchanged, got %q", got)
		}
		if detectCalled {
			t.Error("expected detector not to be called for GIF or text/plain")
		}
	})
}

func TestBuildObjectName(t *testing.T) {
	got := BuildObjectName(999, "https://example.com/pic.png", "image/jpeg")
	if !strings.HasPrefix(got, "devto-images/999/") || !strings.HasSuffix(got, "-en.jpg") {
		t.Errorf("BuildObjectName() = %q", got)
	}
	// Verify hash segment is 16 hex chars: "devto-images/999/" + 16 + "-en.jpg"
	trimmed := strings.TrimPrefix(got, "devto-images/999/")
	trimmed = strings.TrimSuffix(trimmed, "-en.jpg")
	if len(trimmed) != 16 {
		t.Errorf("expected 16-char hash, got %q (len %d)", trimmed, len(trimmed))
	}
}

func TestProcessor_DownloadResilienceAndSkipping(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	tinyPNG := encodeTestPNG(t, 40, 40)
	svgBody := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="100" height="100"></svg>`)

	var sawUserAgent, sawAccept string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawUserAgent = r.Header.Get("User-Agent")
		sawAccept = r.Header.Get("Accept")
		switch r.URL.Path {
		case "/octet.png":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(validPNG)
		case "/no-ct":
			// Deliberately set empty Content-Type; hijack or set empty slice so net/http won't sniff.
			w.Header()["Content-Type"] = nil
			_, _ = w.Write(validPNG)
		case "/diagram.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write(svgBody)
		case "/sniff.svg":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(svgBody)
		case "/tiny.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyPNG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Run("fallback MIME detection from magic bytes and request headers", func(t *testing.T) {
		var detectedMIMEs []string
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, mimeType string) (gemini.Detection, error) {
				detectedMIMEs = append(detectedMIMEs, mimeType)
				return gemini.Detection{HasChinese: false, ChineseChars: 0}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return nil, "", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![a](" + server.URL + "/octet.png) ![b](" + server.URL + "/no-ct)"
		_ = proc.ProcessMarkdown(context.Background(), 1, md)

		if len(detectedMIMEs) != 2 || detectedMIMEs[0] != "image/png" || detectedMIMEs[1] != "image/png" {
			t.Errorf("expected both images detected as image/png via magic bytes, got %v", detectedMIMEs)
		}
		if sawUserAgent == "" || !strings.Contains(sawUserAgent, "devto-blog-translation-tool") {
			t.Errorf("expected custom User-Agent header, got %q", sawUserAgent)
		}
		if !strings.Contains(sawAccept, "image/") {
			t.Errorf("expected Accept header with image/*, got %q", sawAccept)
		}
	})

	t.Run("gracefully skips SVG and tiny images and records stats", func(t *testing.T) {
		detectCalled := false
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalled = true
				return gemini.Detection{HasChinese: true, ChineseChars: 10}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return nil, "", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				return "", nil
			}},
		).WithHTTPClient(server.Client())

		md := "![s1](" + server.URL + "/diagram.svg) ![s2](" + server.URL + "/sniff.svg) ![tiny](" + server.URL + "/tiny.png)"
		got := proc.ProcessMarkdown(context.Background(), 1, md)

		if got != md {
			t.Errorf("expected markdown unchanged, got %q", got)
		}
		if detectCalled {
			t.Error("expected detector not to be called for SVG or tiny images")
		}
		stats := proc.LastStats()
		if stats.Total != 3 || stats.SkippedSVG != 2 || stats.SkippedTooSmall != 1 || stats.FailedTotal() != 0 {
			t.Errorf("unexpected stats: %+v", stats)
		}
	})

	t.Run("WithMaxChineseChars(0) disables character count limit", func(t *testing.T) {
		translated := false
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 999}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				translated = true
				return []byte("ok-img"), "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{HasChineseText: false, PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, objectName string, _ []byte, _ string) (string, error) {
				return "https://storage.googleapis.com/b/" + objectName, nil
			}},
		).WithHTTPClient(server.Client()).WithMaxChineseChars(0).WithSkipDense(false)

		if proc.MaxChineseChars() != 0 {
			t.Fatalf("expected MaxChineseChars()==0, got %d", proc.MaxChineseChars())
		}

		md := "![dense](" + server.URL + "/octet.png)"
		got := proc.ProcessMarkdown(context.Background(), 7, md)
		if !translated || got == md {
			t.Errorf("expected image to be translated when limit is disabled; translated=%v got=%q", translated, got)
		}
	})
}

func TestProcessor_VerificationFeedbackRetrySucceeds(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	var receivedFeedback string
	verifyAttempt := 0
	uploadCalled := false

	proc := NewProcessor(
		&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
			return gemini.Detection{HasChinese: true, ChineseChars: 25}, nil
		}},
		&mockFeedbackTranslator{
			fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return []byte("attempt-1"), "image/png", nil
			},
			feedbackFn: func(_ context.Context, _ []byte, _ string, feedback string) ([]byte, string, error) {
				receivedFeedback = feedback
				return []byte("attempt-2"), "image/png", nil
			},
		},
		&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, gen []byte, _ string) (gemini.Verification, error) {
			verifyAttempt++
			if verifyAttempt == 1 {
				return gemini.Verification{
					HasChineseText:   true,
					PreservesContent: true,
					Reason:           "footer label still in Chinese",
				}, nil
			}
			if string(gen) != "attempt-2" {
				t.Errorf("expected second verification to inspect attempt-2 bytes, got %q", string(gen))
			}
			return gemini.Verification{HasChineseText: false, PreservesContent: true, Reason: "clean"}, nil
		}},
		&mockUploader{fn: func(_ context.Context, objectName string, data []byte, _ string) (string, error) {
			uploadCalled = true
			if string(data) != "attempt-2" {
				t.Errorf("expected attempt-2 uploaded, got %q", string(data))
			}
			return "https://storage.googleapis.com/b/" + objectName, nil
		}},
	).WithHTTPClient(server.Client())

	md := "![ui](" + server.URL + "/ui.png)"
	got := proc.ProcessMarkdown(context.Background(), 55, md)

	if !uploadCalled || got == md {
		t.Fatalf("expected retry to succeed and replace URL; uploadCalled=%v got=%q", uploadCalled, got)
	}
	if !strings.Contains(receivedFeedback, "footer label still in Chinese") {
		t.Errorf("expected feedback to contain verification reason, got %q", receivedFeedback)
	}
	stats := proc.LastStats()
	if stats.Replaced != 1 || stats.FailedTotal() != 0 {
		t.Errorf("unexpected stats: %+v", stats)
	}
}

func TestMimeFromURL(t *testing.T) {
	tests := []struct {
		name   string
		rawURL string
		want   string
	}{
		{name: "png lowercase", rawURL: "https://example.com/a/b.png", want: "image/png"},
		{name: "png uppercase with query", rawURL: "https://example.com/pic.PNG?w=800#frag", want: "image/png"},
		{name: "jpg", rawURL: "https://example.com/photo.jpg", want: "image/jpeg"},
		{name: "jpeg", rawURL: "https://example.com/photo.JPEG", want: "image/jpeg"},
		{name: "webp", rawURL: "https://example.com/img.webp", want: "image/webp"},
		{name: "gif", rawURL: "https://example.com/anim.gif", want: "image/gif"},
		{name: "svg", rawURL: "https://example.com/icon.svg", want: "image/svg+xml"},
		{name: "unsupported ext", rawURL: "https://example.com/pic.bmp", want: ""},
		{name: "no ext", rawURL: "https://example.com/image", want: ""},
		{name: "invalid URL", rawURL: "://bad-url", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mimeFromURL(tt.rawURL); got != tt.want {
				t.Errorf("mimeFromURL(%q) = %q, want %q", tt.rawURL, got, tt.want)
			}
		})
	}
}

func TestProcessor_WithMinImageDimension(t *testing.T) {
	smallPNG := encodeTestPNG(t, 40, 40)
	medPNG := encodeTestPNG(t, 200, 150)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		switch r.URL.Path {
		case "/small.png":
			_, _ = w.Write(smallPNG)
		case "/med.png":
			_, _ = w.Write(medPNG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Run("custom positive threshold skips medium image and ignores negative value", func(t *testing.T) {
		detectCalled := false
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalled = true
				return gemini.Detection{HasChinese: false}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) { return nil, "", nil }},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) { return "", nil }},
		).WithHTTPClient(server.Client()).WithMinImageDimension(300).WithMinImageDimension(-5)

		if proc.minImageDimension != 300 {
			t.Fatalf("minImageDimension = %d, want 300", proc.minImageDimension)
		}

		_ = proc.ProcessMarkdown(context.Background(), 1, "![m]("+server.URL+"/med.png)")
		if detectCalled {
			t.Error("expected detector not to be called for image below minImageDimension")
		}
		if stats := proc.LastStats(); stats.SkippedTooSmall != 1 {
			t.Errorf("expected SkippedTooSmall=1, got %+v", stats)
		}
	})

	t.Run("zero disables small image skipping", func(t *testing.T) {
		detectCalled := false
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalled = true
				return gemini.Detection{HasChinese: false}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) { return nil, "", nil }},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) { return "", nil }},
		).WithHTTPClient(server.Client()).WithMinImageDimension(0)

		_ = proc.ProcessMarkdown(context.Background(), 1, "![s]("+server.URL+"/small.png)")
		if !detectCalled {
			t.Error("expected detector to be called when minImageDimension is 0")
		}
		if stats := proc.LastStats(); stats.SkippedTooSmall != 0 || stats.SkippedNoChinese != 1 {
			t.Errorf("unexpected stats: %+v", stats)
		}
	})
}

func TestProcessor_WithUploadTimeout(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	var uploadErr error
	proc := NewProcessor(
		&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
			return gemini.Detection{HasChinese: true, ChineseChars: 5}, nil
		}},
		&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
			return []byte("out"), "image/png", nil
		}},
		&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
			return gemini.Verification{HasChineseText: false, PreservesContent: true}, nil
		}},
		&mockUploader{fn: func(ctx context.Context, _ string, _ []byte, _ string) (string, error) {
			select {
			case <-ctx.Done():
				uploadErr = ctx.Err()
				return "", ctx.Err()
			case <-time.After(2 * time.Second):
				return "https://storage.example.com/late", nil
			}
		}},
	).WithHTTPClient(server.Client()).WithUploadTimeout(30 * time.Millisecond).WithUploadTimeout(0).WithUploadTimeout(-time.Second)

	if proc.uploadTimeout != 30*time.Millisecond {
		t.Fatalf("uploadTimeout = %v, want 30ms", proc.uploadTimeout)
	}

	md := "![a](" + server.URL + "/a.png)"
	got := proc.ProcessMarkdown(context.Background(), 1, md)
	if got != md {
		t.Errorf("expected original markdown on upload timeout, got %q", got)
	}
	if !errors.Is(uploadErr, context.DeadlineExceeded) {
		t.Errorf("expected DeadlineExceeded in uploader, got %v", uploadErr)
	}
	if stats := proc.LastStats(); stats.FailedUpload != 1 {
		t.Errorf("expected FailedUpload=1, got %+v", stats)
	}
}

type mockCachingUploader struct {
	uploadFn    func(ctx context.Context, objectName string, data []byte, contentType string) (string, error)
	existsFn    func(ctx context.Context, objectName string) (bool, error)
	publicURLFn func(objectName string) string
}

func (m *mockCachingUploader) Upload(ctx context.Context, objectName string, data []byte, contentType string) (string, error) {
	return m.uploadFn(ctx, objectName, data, contentType)
}

func (m *mockCachingUploader) Exists(ctx context.Context, objectName string) (bool, error) {
	return m.existsFn(ctx, objectName)
}

func (m *mockCachingUploader) PublicURL(objectName string) string {
	if m.publicURLFn != nil {
		return m.publicURLFn(objectName)
	}
	return "https://storage.googleapis.com/test-bucket/" + objectName
}

func TestProcessor_BoundedConcurrencyAndDeterminism(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	var mdBuilder strings.Builder
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&mdBuilder, "Section %d:\n![img%d](%s/img%d.png)\n\n", i, i, server.URL, i)
	}
	markdown := mdBuilder.String()

	runWithConcurrency := func(concurrency int) (string, Stats, int32) {
		var active atomic.Int32
		var maxActive atomic.Int32

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
				active.Add(-1)
				return gemini.Detection{HasChinese: true, ChineseChars: 10}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{HasChineseText: false, PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, objectName string, _ []byte, _ string) (string, error) {
				return "https://storage.googleapis.com/bucket/" + objectName, nil
			}},
		).WithHTTPClient(server.Client()).WithConcurrency(concurrency).WithRateLimit(0)

		out := proc.ProcessMarkdown(context.Background(), 42, markdown)
		return out, proc.LastStats(), maxActive.Load()
	}

	seqOut, seqStats, seqMax := runWithConcurrency(1)
	concOut, concStats, concMax := runWithConcurrency(2)

	if seqOut != concOut {
		t.Errorf("concurrent output differs from sequential output:\nseq:\n%s\nconc:\n%s", seqOut, concOut)
	}
	if seqStats != concStats || concStats.Replaced != 6 || concStats.Total != 6 {
		t.Errorf("stats mismatch: seq=%+v conc=%+v", seqStats, concStats)
	}
	if seqMax != 1 {
		t.Errorf("sequential maxActive = %d, want 1", seqMax)
	}
	if concMax > 2 {
		t.Errorf("concurrent maxActive = %d, exceeded bound 2", concMax)
	}
	if concMax < 2 {
		t.Errorf("concurrent maxActive = %d, expected parallel execution of 2 workers", concMax)
	}
}

func TestProcessor_RateLimiterAndCancellation(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	t.Run("rate limiter invokes sleep for subsequent images", func(t *testing.T) {
		var sleepCalls atomic.Int32
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: false}, nil
			}},
			&mockTranslator{},
			&mockVerifier{},
			&mockUploader{},
		).WithHTTPClient(server.Client()).
			WithConcurrency(2).
			WithRateLimit(50 * time.Millisecond).
			WithSleepFunc(func(_ context.Context, d time.Duration) error {
				if d > 0 {
					sleepCalls.Add(1)
				}
				return nil
			})

		md := fmt.Sprintf("![1](%s/1.png)\n![2](%s/2.png)\n![3](%s/3.png)", server.URL, server.URL, server.URL)
		proc.ProcessMarkdown(context.Background(), 1, md)
		if sleepCalls.Load() < 2 {
			t.Errorf("expected at least 2 rate-limit sleep calls for 3 images, got %d", sleepCalls.Load())
		}
	})

	t.Run("context cancellation aborts remaining images", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var detectCalls atomic.Int32

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				if detectCalls.Add(1) == 1 {
					cancel()
				}
				return gemini.Detection{HasChinese: false}, nil
			}},
			&mockTranslator{},
			&mockVerifier{},
			&mockUploader{},
		).WithHTTPClient(server.Client()).WithConcurrency(1).WithRateLimit(0)

		md := fmt.Sprintf("![1](%s/1.png)\n![2](%s/2.png)\n![3](%s/3.png)", server.URL, server.URL, server.URL)
		proc.ProcessMarkdown(ctx, 1, md)
		if detectCalls.Load() != 1 {
			t.Errorf("expected processing to stop after 1st image on cancel, got %d detect calls", detectCalls.Load())
		}
	})
}

func TestProcessor_GCSCache(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	var downloadCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloadCalls.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	imgURL := server.URL + "/cached.png"
	expectedObj := BuildObjectName(99, imgURL, "image/png")
	cachedPublicURL := "https://storage.googleapis.com/test-bucket/" + expectedObj

	t.Run("cache hit skips download, detect, generate, verify, and upload", func(t *testing.T) {
		downloadCalls.Store(0)
		var detectCalls, genCalls, verifyCalls, uploadCalls atomic.Int32

		uploader := &mockCachingUploader{
			existsFn: func(_ context.Context, obj string) (bool, error) {
				return obj == expectedObj, nil
			},
			uploadFn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalls.Add(1)
				return "", errors.New("should not upload on cache hit")
			},
		}

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalls.Add(1)
				return gemini.Detection{HasChinese: true, ChineseChars: 5}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				genCalls.Add(1)
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				verifyCalls.Add(1)
				return gemini.Verification{PreservesContent: true}, nil
			}},
			uploader,
		).WithHTTPClient(server.Client()).WithRateLimit(0)

		md := "![alt](" + imgURL + ")"
		got := proc.ProcessMarkdown(context.Background(), 99, md)
		want := "![alt](" + cachedPublicURL + ")"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if downloadCalls.Load() != 0 || detectCalls.Load() != 0 || genCalls.Load() != 0 || verifyCalls.Load() != 0 || uploadCalls.Load() != 0 {
			t.Errorf("expected zero downstream calls on cache hit, got download=%d detect=%d gen=%d verify=%d upload=%d",
				downloadCalls.Load(), detectCalls.Load(), genCalls.Load(), verifyCalls.Load(), uploadCalls.Load())
		}
		stats := proc.LastStats()
		if stats.SkippedCached != 1 || stats.SkippedTotal() != 1 || stats.Replaced != 0 {
			t.Errorf("unexpected stats on cache hit: %+v", stats)
		}
	})

	t.Run("cache disabled bypasses Exists check and runs full pipeline", func(t *testing.T) {
		downloadCalls.Store(0)
		var existsCalls, uploadCalls atomic.Int32

		uploader := &mockCachingUploader{
			existsFn: func(_ context.Context, _ string) (bool, error) {
				existsCalls.Add(1)
				return true, nil
			},
			uploadFn: func(_ context.Context, obj string, _ []byte, _ string) (string, error) {
				uploadCalls.Add(1)
				return "https://storage.googleapis.com/test-bucket/" + obj, nil
			},
		}

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 5}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{PreservesContent: true}, nil
			}},
			uploader,
		).WithHTTPClient(server.Client()).WithCacheEnabled(false).WithRateLimit(0)

		if proc.CacheEnabled() {
			t.Fatal("expected CacheEnabled() to be false")
		}

		md := "![alt](" + imgURL + ")"
		got := proc.ProcessMarkdown(context.Background(), 99, md)
		if !strings.Contains(got, cachedPublicURL) {
			t.Errorf("expected uploaded URL in output, got %q", got)
		}
		if existsCalls.Load() != 0 {
			t.Errorf("expected 0 Exists calls when cache disabled, got %d", existsCalls.Load())
		}
		if uploadCalls.Load() != 1 {
			t.Errorf("expected 1 Upload call, got %d", uploadCalls.Load())
		}
		if stats := proc.LastStats(); stats.Replaced != 1 || stats.SkippedCached != 0 {
			t.Errorf("unexpected stats: %+v", stats)
		}
	})

	t.Run("cache Exists error falls back gracefully to normal pipeline", func(t *testing.T) {
		downloadCalls.Store(0)
		var uploadCalls atomic.Int32

		uploader := &mockCachingUploader{
			existsFn: func(_ context.Context, _ string) (bool, error) {
				return false, errors.New("gcs transient error")
			},
			uploadFn: func(_ context.Context, obj string, _ []byte, _ string) (string, error) {
				uploadCalls.Add(1)
				return "https://storage.googleapis.com/test-bucket/" + obj, nil
			},
		}

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 5}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{PreservesContent: true}, nil
			}},
			uploader,
		).WithHTTPClient(server.Client()).WithRateLimit(0)

		md := "![alt](" + imgURL + ")"
		got := proc.ProcessMarkdown(context.Background(), 99, md)
		if !strings.Contains(got, cachedPublicURL) {
			t.Errorf("expected fallback upload URL in output, got %q", got)
		}
		if uploadCalls.Load() != 1 {
			t.Errorf("expected 1 Upload call on Exists error fallback, got %d", uploadCalls.Load())
		}
	})
}

func TestProcessor_UploadRetry(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	t.Run("retries transient upload failures and succeeds on 3rd attempt", func(t *testing.T) {
		var attempts atomic.Int32
		var mu sync.Mutex
		var delays []time.Duration

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 5}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, obj string, _ []byte, _ string) (string, error) {
				if attempts.Add(1) < 3 {
					return "", errors.New("temporary gcs 503")
				}
				return "https://storage.googleapis.com/bucket/" + obj, nil
			}},
		).WithHTTPClient(server.Client()).
			WithRateLimit(0).
			WithUploadRetry(3, 100*time.Millisecond).
			WithSleepFunc(func(_ context.Context, d time.Duration) error {
				mu.Lock()
				delays = append(delays, d)
				mu.Unlock()
				return nil
			})

		md := "![a](" + server.URL + "/retry.png)"
		got := proc.ProcessMarkdown(context.Background(), 7, md)
		if !strings.Contains(got, "https://storage.googleapis.com/bucket/") {
			t.Errorf("expected replacement after retry, got %q", got)
		}
		if attempts.Load() != 3 {
			t.Errorf("attempts = %d, want 3", attempts.Load())
		}
		if len(delays) != 2 || delays[0] != 100*time.Millisecond || delays[1] != 200*time.Millisecond {
			t.Errorf("unexpected retry delays: %v", delays)
		}
		if stats := proc.LastStats(); stats.Replaced != 1 || stats.FailedUpload != 0 {
			t.Errorf("unexpected stats: %+v", stats)
		}
	})

	t.Run("keeps original after exhausting 3 upload attempts", func(t *testing.T) {
		var attempts atomic.Int32
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 5}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				attempts.Add(1)
				return "", errors.New("permanent gcs error")
			}},
		).WithHTTPClient(server.Client()).
			WithRateLimit(0).
			WithUploadRetry(3, 10*time.Millisecond).
			WithSleepFunc(func(_ context.Context, _ time.Duration) error { return nil })

		md := "![a](" + server.URL + "/fail.png)"
		got := proc.ProcessMarkdown(context.Background(), 7, md)
		if got != md {
			t.Errorf("expected original markdown on exhausted upload retries, got %q", got)
		}
		if attempts.Load() != 3 {
			t.Errorf("attempts = %d, want 3", attempts.Load())
		}
		if stats := proc.LastStats(); stats.FailedUpload != 1 || stats.Replaced != 0 {
			t.Errorf("unexpected stats: %+v", stats)
		}
	})
}

func TestProcessor_ProcessTranslatedMarkdown(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	var requestedPaths []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestedPaths = append(requestedPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	t.Run("downloads from original URL and replaces altered URL in translated markdown", func(t *testing.T) {
		requestedPaths = nil
		origURL := server.URL + "/orig.png?v=1&lang=zh"
		mangledURL := server.URL + "/orig.png?v=1"
		origMD := "說明：\n![圖一](" + origURL + ")"
		transMD := "Description:\n![Figure 1](" + mangledURL + ")"

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 10}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, obj string, _ []byte, _ string) (string, error) {
				return "https://storage.googleapis.com/bucket/" + obj, nil
			}},
		).WithHTTPClient(server.Client()).WithRateLimit(0)

		got := proc.ProcessTranslatedMarkdown(context.Background(), 55, origMD, transMD)
		expectedURL := "https://storage.googleapis.com/bucket/" + BuildObjectName(55, origURL, "image/png")
		want := "Description:\n![Figure 1](" + expectedURL + ")"
		if got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
		if len(requestedPaths) != 1 || requestedPaths[0] != "/orig.png" {
			t.Errorf("unexpected requested paths: %v", requestedPaths)
		}
	})

	t.Run("image count mismatch warns, skips processing, and keeps translated markdown unchanged", func(t *testing.T) {
		var detectCalls atomic.Int32
		origMD := fmt.Sprintf("![1](%s/1.png)\n![2](%s/2.png)", server.URL, server.URL)
		transMD := fmt.Sprintf("![1](%s/1.png)", server.URL)

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				detectCalls.Add(1)
				return gemini.Detection{HasChinese: true, ChineseChars: 10}, nil
			}},
			&mockTranslator{},
			&mockVerifier{},
			&mockUploader{},
		).WithHTTPClient(server.Client()).WithRateLimit(0)

		got := proc.ProcessTranslatedMarkdown(context.Background(), 55, origMD, transMD)
		if got != transMD {
			t.Errorf("expected translated markdown unchanged on count mismatch, got %q", got)
		}
		if detectCalls.Load() != 0 {
			t.Errorf("expected 0 detect calls on count mismatch, got %d", detectCalls.Load())
		}
	})
}

func TestProcessor_DenseAndScreenshotSkipping(t *testing.T) {
	png1MP := encodeTestPNG(t, 1000, 1000)
	png16x9 := encodeTestPNG(t, 1600, 900)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		switch r.URL.Path {
		case "/1mp.png":
			_, _ = w.Write(png1MP)
		default:
			_, _ = w.Write(png16x9)
		}
	}))
	defer server.Close()

	t.Run("skips terminal and code screenshots by image_type even with few chars", func(t *testing.T) {
		for _, imgType := range []string{
			gemini.ImageTypeTerminalScreenshot,
			gemini.ImageTypeCodeScreenshot,
			"terminal",
			"code",
		} {
			t.Run(imgType, func(t *testing.T) {
				translateCalled := false
				uploadCalled := false
				proc := NewProcessor(
					&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
						return gemini.Detection{HasChinese: true, ChineseChars: 25, ImageType: imgType}, nil
					}},
					&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
						translateCalled = true
						return png1MP, "image/png", nil
					}},
					&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
						return gemini.Verification{PreservesContent: true}, nil
					}},
					&mockUploader{fn: func(_ context.Context, obj string, _ []byte, _ string) (string, error) {
						uploadCalled = true
						return "https://storage.googleapis.com/b/" + obj, nil
					}},
				).WithHTTPClient(server.Client()).WithRateLimit(0)

				md := "![term](" + server.URL + "/1mp.png)"
				got := proc.ProcessMarkdown(context.Background(), 10, md)
				if got != md || translateCalled || uploadCalled {
					t.Errorf("expected screenshot type %q to be skipped; translate=%v upload=%v", imgType, translateCalled, uploadCalled)
				}
				stats := proc.LastStats()
				if stats.SkippedDense != 1 || stats.SkippedTotal() != 1 || stats.Replaced != 0 {
					t.Errorf("unexpected stats for %q: %+v", imgType, stats)
				}
			})
		}
	})

	t.Run("skips high chars-per-MP image regardless of image_type", func(t *testing.T) {
		translateCalled := false
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 400, ImageType: gemini.ImageTypeUI}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				translateCalled = true
				return png1MP, "image/png", nil
			}},
			&mockVerifier{},
			&mockUploader{},
		).WithHTTPClient(server.Client()).WithRateLimit(0).WithMaxChineseChars(0).WithMaxCharsPerMP(300)

		md := "![dense](" + server.URL + "/1mp.png)"
		got := proc.ProcessMarkdown(context.Background(), 11, md)
		if got != md || translateCalled {
			t.Errorf("expected dense image to be skipped; translateCalled=%v", translateCalled)
		}
		if st := proc.LastStats(); st.SkippedDense != 1 || st.SkippedTooDense != 0 {
			t.Errorf("expected SkippedDense=1 SkippedTooDense=0, got %+v", st)
		}
	})

	t.Run("allows low-density diagram through", func(t *testing.T) {
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 80, ImageType: gemini.ImageTypeDiagram}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return png16x9, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, obj string, _ []byte, _ string) (string, error) {
				return "https://storage.googleapis.com/b/" + obj, nil
			}},
		).WithHTTPClient(server.Client()).WithRateLimit(0).WithMaxCharsPerMP(300)

		md := "![arch](" + server.URL + "/16x9.png)"
		got := proc.ProcessMarkdown(context.Background(), 12, md)
		if got == md {
			t.Fatal("expected low-density diagram to be replaced")
		}
		if st := proc.LastStats(); st.Replaced != 1 || st.SkippedDense != 0 {
			t.Errorf("unexpected stats: %+v", st)
		}
	})

	t.Run("WithSkipDense(false) disables screenshot and density skip while keeping MaxChineseChars", func(t *testing.T) {
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				return gemini.Detection{HasChinese: true, ChineseChars: 400, ImageType: gemini.ImageTypeTerminalScreenshot}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				return png1MP, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				return gemini.Verification{PreservesContent: true}, nil
			}},
			&mockUploader{fn: func(_ context.Context, obj string, _ []byte, _ string) (string, error) {
				return "https://storage.googleapis.com/b/" + obj, nil
			}},
		).WithHTTPClient(server.Client()).WithRateLimit(0).WithSkipDense(false).WithMaxChineseChars(0)

		if proc.SkipDense() {
			t.Fatal("expected SkipDense()==false")
		}
		md := "![term](" + server.URL + "/1mp.png)"
		got := proc.ProcessMarkdown(context.Background(), 13, md)
		if got == md || proc.LastStats().Replaced != 1 {
			t.Errorf("expected screenshot to be replaced when SkipDense=false and MaxChineseChars=0; stats=%+v", proc.LastStats())
		}
	})
}

func TestProcessor_VerificationGarbledAndCropped(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	cases := []struct {
		name         string
		v            gemini.Verification
		wantFeedback string
	}{
		{
			name:         "garbled text rejected and never passed",
			v:            gemini.Verification{PreservesContent: true, HasGarbledText: true, Reason: "repeated 'tryou to'"},
			wantFeedback: "garbled",
		},
		{
			name:         "cropped text rejected and never passed",
			v:            gemini.Verification{PreservesContent: true, HasCroppedText: true, Reason: "right edge clipped"},
			wantFeedback: "cropped",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotFeedback string
			verifyCalls := 0
			uploadCalled := false

			proc := NewProcessor(
				&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
					return gemini.Detection{HasChinese: true, ChineseChars: 20}, nil
				}},
				&mockFeedbackTranslator{
					fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
						return validPNG, "image/png", nil
					},
					feedbackFn: func(_ context.Context, _ []byte, _ string, feedback string) ([]byte, string, error) {
						gotFeedback = feedback
						return validPNG, "image/png", nil
					},
				},
				&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
					verifyCalls++
					return tc.v, nil
				}},
				&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
					uploadCalled = true
					return "", nil
				}},
			).WithHTTPClient(server.Client()).WithRateLimit(0)

			md := "![img](" + server.URL + "/a.png)"
			got := proc.ProcessMarkdown(context.Background(), 20, md)
			if got != md || uploadCalled {
				t.Errorf("defective image must never be uploaded/replaced; uploadCalled=%v", uploadCalled)
			}
			if verifyCalls != 2 {
				t.Errorf("expected 2 verify calls, got %d", verifyCalls)
			}
			if !strings.Contains(strings.ToLower(gotFeedback), tc.wantFeedback) {
				t.Errorf("expected feedback to mention %q, got %q", tc.wantFeedback, gotFeedback)
			}
			if st := proc.LastStats(); st.FailedVerify != 1 || st.Replaced != 0 {
				t.Errorf("expected FailedVerify=1 Replaced=0, got %+v", st)
			}
		})
	}
}

func TestProcessor_ImageTimeBudgetWithFakeClock(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 150)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	defer server.Close()

	t.Run("stops before retry when fake clock exceeds budget", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		genCalls := 0
		verifyCalls := 0
		uploadCalled := false

		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				advance(30 * time.Second)
				return gemini.Detection{HasChinese: true, ChineseChars: 20}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				genCalls++
				advance(3 * time.Minute)
				return validPNG, "image/png", nil
			}},
			&mockVerifier{fn: func(_ context.Context, _ []byte, _ string, _ []byte, _ string) (gemini.Verification, error) {
				verifyCalls++
				advance(2 * time.Minute) // total 5m30s > 5m budget
				return gemini.Verification{PreservesContent: true, HasGarbledText: true, Reason: "garbled"}, nil
			}},
			&mockUploader{fn: func(_ context.Context, _ string, _ []byte, _ string) (string, error) {
				uploadCalled = true
				return "", nil
			}},
		).WithHTTPClient(server.Client()).
			WithRateLimit(0).
			WithImageTimeBudget(5 * time.Minute).
			WithClockFunc(clock)

		md := "![img](" + server.URL + "/a.png)"
		got := proc.ProcessMarkdown(context.Background(), 30, md)
		if got != md || uploadCalled {
			t.Errorf("expected original kept on budget exhaustion; uploadCalled=%v", uploadCalled)
		}
		if genCalls != 1 || verifyCalls != 1 {
			t.Errorf("expected 1 generate and 1 verify (no retry after budget exceeded), got gen=%d verify=%d", genCalls, verifyCalls)
		}
		if st := proc.LastStats(); st.FailedVerify != 1 || st.Replaced != 0 {
			t.Errorf("expected FailedVerify=1 Replaced=0, got %+v", st)
		}
	})

	t.Run("stops before generation when detection already exceeded budget", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		genCalled := false
		proc := NewProcessor(
			&mockDetector{fn: func(_ context.Context, _ []byte, _ string) (gemini.Detection, error) {
				mu.Lock()
				now = now.Add(6 * time.Minute)
				mu.Unlock()
				return gemini.Detection{HasChinese: true, ChineseChars: 20}, nil
			}},
			&mockTranslator{fn: func(_ context.Context, _ []byte, _ string) ([]byte, string, error) {
				genCalled = true
				return validPNG, "image/png", nil
			}},
			&mockVerifier{},
			&mockUploader{},
		).WithHTTPClient(server.Client()).
			WithRateLimit(0).
			WithImageTimeBudget(5 * time.Minute).
			WithClockFunc(clock)

		if proc.ImageTimeBudget() != 5*time.Minute {
			t.Fatalf("expected ImageTimeBudget=5m, got %v", proc.ImageTimeBudget())
		}

		md := "![img](" + server.URL + "/a.png)"
		got := proc.ProcessMarkdown(context.Background(), 31, md)
		if got != md || genCalled {
			t.Errorf("expected generation skipped when budget exceeded; genCalled=%v", genCalled)
		}
		if st := proc.LastStats(); st.FailedGenerate != 1 {
			t.Errorf("expected FailedGenerate=1, got %+v", st)
		}
	})
}
