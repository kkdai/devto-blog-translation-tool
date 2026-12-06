package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

// makeVP8LWebPHeader builds a minimal valid RIFF/WEBP/VP8L header with the given width and height
// suitable for image.DecodeConfig with golang.org/x/image/webp.
func makeVP8LWebPHeader(width, height int) []byte {
	// VP8L bitstream: 0x2f signature, followed by 28-bit packed (width-1:14 bits, height-1:14 bits, alpha:1, version:3).
	bits := uint32((width - 1) & 0x3fff)
	bits |= uint32((height-1)&0x3fff) << 14
	vp8l := make([]byte, 8)
	vp8l[0] = 0x2f
	binary.LittleEndian.PutUint32(vp8l[1:5], bits)

	var buf bytes.Buffer
	buf.WriteString("RIFF")
	riffSize := uint32(4 + 8 + len(vp8l))
	_ = binary.Write(&buf, binary.LittleEndian, riffSize)
	buf.WriteString("WEBP")
	buf.WriteString("VP8L")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(vp8l)))
	buf.Write(vp8l)
	return buf.Bytes()
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y += 17 {
		for x := 0; x < w; x += 17 {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("failed to encode test png: %v", err)
	}
	return buf.Bytes()
}

func TestParseChineseDetectionJSON(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    Detection
		wantErr bool
	}{
		{
			name: "true json with char count and image type",
			raw:  `{"has_chinese_text": true, "chinese_char_count": 25, "image_type": "terminal_screenshot"}`,
			want: Detection{HasChinese: true, ChineseChars: 25, ImageType: ImageTypeTerminalScreenshot},
		},
		{
			name: "image type normalized to lowercase trimmed",
			raw:  `{"has_chinese_text": true, "chinese_char_count": 10, "image_type": "  Code_Screenshot "}`,
			want: Detection{HasChinese: true, ChineseChars: 10, ImageType: ImageTypeCodeScreenshot},
		},
		{
			name: "true json with char count",
			raw:  `{"has_chinese_text": true, "chinese_char_count": 25}`,
			want: Detection{HasChinese: true, ChineseChars: 25},
		},
		{
			name: "false json with zero count",
			raw:  `{"has_chinese_text": false, "chinese_char_count": 0}`,
			want: Detection{HasChinese: false, ChineseChars: 0},
		},
		{
			name: "wrapped in json markdown fence",
			raw:  "```json\n{\"has_chinese_text\": true, \"chinese_char_count\": 120}\n```",
			want: Detection{HasChinese: true, ChineseChars: 120},
		},
		{
			name: "missing char count defaults to zero",
			raw:  `{"has_chinese_text": true}`,
			want: Detection{HasChinese: true, ChineseChars: 0},
		},
		{
			name: "negative char count clamped to zero",
			raw:  `{"has_chinese_text": true, "chinese_char_count": -5}`,
			want: Detection{HasChinese: true, ChineseChars: 0},
		},
		{
			name:    "invalid json returns error",
			raw:     `not valid json`,
			wantErr: true,
		},
		{
			name:    "empty response returns error",
			raw:     "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseChineseDetectionJSON(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseChineseDetectionJSON(%q) expected error, got nil (%+v)", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseChineseDetectionJSON(%q) unexpected error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("parseChineseDetectionJSON(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestClosestAspectRatio(t *testing.T) {
	tests := []struct {
		name   string
		width  int
		height int
		want   string
	}{
		{name: "exact square", width: 1000, height: 1000, want: "1:1"},
		{name: "near square diagram 2880x2570", width: 2880, height: 2570, want: "1:1"},
		{name: "exact 4:3", width: 1600, height: 1200, want: "4:3"},
		{name: "exact 3:4", width: 1200, height: 1600, want: "3:4"},
		{name: "exact 3:2", width: 1500, height: 1000, want: "3:2"},
		{name: "exact 2:3", width: 1000, height: 1500, want: "2:3"},
		{name: "exact 16:9", width: 1920, height: 1080, want: "16:9"},
		{name: "exact 9:16", width: 1080, height: 1920, want: "9:16"},
		{name: "exact 21:9", width: 2100, height: 900, want: "21:9"},
		{name: "ultrawide 3440x1440", width: 3440, height: 1440, want: "21:9"},
		{name: "zero width returns empty", width: 0, height: 100, want: ""},
		{name: "negative height returns empty", width: 100, height: -50, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := closestAspectRatio(tt.width, tt.height); got != tt.want {
				t.Errorf("closestAspectRatio(%d, %d) = %q, want %q", tt.width, tt.height, got, tt.want)
			}
		})
	}
}

func TestDetectAspectRatio(t *testing.T) {
	pngBytes := makeTestPNG(t, 160, 90)
	if got := detectAspectRatio(pngBytes); got != "16:9" {
		t.Errorf("detectAspectRatio(png 160x90) = %q, want 16:9", got)
	}

	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, image.NewRGBA(image.Rect(0, 0, 120, 160)), nil); err != nil {
		t.Fatalf("failed to encode jpeg: %v", err)
	}
	if got := detectAspectRatio(jpgBuf.Bytes()); got != "3:4" {
		t.Errorf("detectAspectRatio(jpeg 120x160) = %q, want 3:4", got)
	}

	webpBytes := makeVP8LWebPHeader(1600, 900)
	if got := detectAspectRatio(webpBytes); got != "16:9" {
		t.Errorf("detectAspectRatio(webp 1600x900) = %q, want 16:9", got)
	}

	if got := detectAspectRatio([]byte("not-an-image")); got != "" {
		t.Errorf("detectAspectRatio(invalid) = %q, want empty", got)
	}
}

func TestPreprocessImage(t *testing.T) {
	t.Run("small image within limits is unchanged", func(t *testing.T) {
		orig := makeTestPNG(t, 400, 300)
		out, mimeOut, changed := preprocessImage(orig, "image/png", 2048, 4*1024*1024)
		if changed {
			t.Error("expected changed=false for image within limits")
		}
		if mimeOut != "image/png" || !bytes.Equal(out, orig) {
			t.Error("expected original bytes and MIME unchanged")
		}
	})

	t.Run("oversized dimensions are downscaled proportionally", func(t *testing.T) {
		orig := makeTestPNG(t, 3000, 1500)
		out, mimeOut, changed := preprocessImage(orig, "image/png", 1000, 4*1024*1024)
		if !changed {
			t.Fatal("expected changed=true for oversized image")
		}
		if mimeOut != "image/png" {
			t.Errorf("expected image/png when resized PNG fits limit, got %q", mimeOut)
		}
		w, h, ok := DecodeImageDimensions(out)
		if !ok || w != 1000 || h != 500 {
			t.Errorf("resized dimensions = %dx%d (ok=%v), want 1000x500", w, h, ok)
		}
	})

	t.Run("byte-oversized PNG falls back to JPEG compression", func(t *testing.T) {
		orig := makeTestPNG(t, 800, 600)
		// Force a tight maxBytes threshold smaller than even BestCompression PNG.
		out, mimeOut, changed := preprocessImage(orig, "image/png", 2048, 200)
		if !changed {
			t.Fatal("expected changed=true when exceeding maxBytes")
		}
		if mimeOut != "image/jpeg" {
			t.Errorf("expected fallback to image/jpeg, got %q", mimeOut)
		}
		if len(out) == 0 {
			t.Error("expected non-empty JPEG output")
		}
	})

	t.Run("undecodable bytes returned unchanged", func(t *testing.T) {
		raw := []byte("fake-image-bytes")
		out, mimeOut, changed := preprocessImage(raw, "image/png", 100, 5)
		if changed || mimeOut != "image/png" || !bytes.Equal(out, raw) {
			t.Error("expected undecodable bytes to be returned unchanged")
		}
	})
}

func TestFitDimensions(t *testing.T) {
	tests := []struct {
		name   string
		w, h   int
		maxDim int
		wantW  int
		wantH  int
	}{
		{name: "within limits unchanged", w: 800, h: 600, maxDim: 1000, wantW: 800, wantH: 600},
		{name: "exact boundary unchanged", w: 1000, h: 1000, maxDim: 1000, wantW: 1000, wantH: 1000},
		{name: "landscape scaled down", w: 4000, h: 2000, maxDim: 1000, wantW: 1000, wantH: 500},
		{name: "portrait scaled down", w: 2000, h: 4000, maxDim: 1000, wantW: 500, wantH: 1000},
		{name: "square scaled down", w: 2500, h: 2500, maxDim: 1000, wantW: 1000, wantH: 1000},
		{name: "extreme landscape clamps height to 1", w: 10000, h: 1, maxDim: 100, wantW: 100, wantH: 1},
		{name: "extreme portrait clamps width to 1", w: 1, h: 10000, maxDim: 100, wantW: 1, wantH: 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotW, gotH := fitDimensions(tt.w, tt.h, tt.maxDim)
			if gotW != tt.wantW || gotH != tt.wantH {
				t.Errorf("fitDimensions(%d, %d, %d) = (%d, %d), want (%d, %d)",
					tt.w, tt.h, tt.maxDim, gotW, gotH, tt.wantW, tt.wantH)
			}
		})
	}
}

func TestImageSizeFallbackChain(t *testing.T) {
	largePNG := makeTestPNG(t, 1600, 1200)
	smallPNG := makeTestPNG(t, 800, 600)

	tests := []struct {
		name       string
		configured string
		data       []byte
		want       []string
	}{
		{name: "4K large", configured: "4K", data: largePNG, want: []string{"4K", "2K", "1K", ""}},
		{name: "2K large", configured: "2K", data: largePNG, want: []string{"2K", "1K", ""}},
		{name: "1K large", configured: "1K", data: largePNG, want: []string{"1K", ""}},
		{name: "2K small starts at 1K", configured: "2K", data: smallPNG, want: []string{"1K", ""}},
		{name: "4K small starts at 1K", configured: "4K", data: smallPNG, want: []string{"1K", ""}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := imageSizeFallbackChain(tt.configured, tt.data)
			if len(got) != len(tt.want) {
				t.Fatalf("imageSizeFallbackChain = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("chain[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestExtractImageFromResponse(t *testing.T) {
	t.Run("nil response is retryable", func(t *testing.T) {
		_, _, err := extractImageFromResponse(nil)
		if err == nil {
			t.Fatal("expected error for nil response")
		}
		if !isRetryableError(context.Background(), err) {
			t.Errorf("expected retryable error, got %v", err)
		}
	})

	t.Run("prompt safety block is non-degradable", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			PromptFeedback: &genai.GenerateContentResponsePromptFeedback{
				BlockReason:        genai.BlockedReasonSafety,
				BlockReasonMessage: "unsafe prompt",
			},
		}
		_, _, err := extractImageFromResponse(resp)
		if err == nil {
			t.Fatal("expected error for blocked prompt")
		}
		if !strings.Contains(err.Error(), "SAFETY") {
			t.Errorf("expected error to mention SAFETY, got %v", err)
		}
		if !isNonDegradableError(context.Background(), err) {
			t.Error("expected non-degradable error for safety block")
		}
	})

	t.Run("nil candidate is retryable", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{nil},
		}
		_, _, err := extractImageFromResponse(resp)
		if err == nil || !isRetryableError(context.Background(), err) {
			t.Errorf("expected retryable error for nil candidate, got %v", err)
		}
	})

	t.Run("image safety finish reason is non-degradable", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonImageSafety,
					Content: &genai.Content{
						Parts: []*genai.Part{{Text: "cannot generate"}},
					},
				},
			},
		}
		_, _, err := extractImageFromResponse(resp)
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "IMAGE_SAFETY") || !strings.Contains(err.Error(), "cannot generate") {
			t.Errorf("expected diagnostic details in error, got %v", err)
		}
		if !isNonDegradableError(context.Background(), err) {
			t.Error("expected non-degradable error for IMAGE_SAFETY")
		}
	})

	t.Run("text-only response is retryable with diagnostic text", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{{Text: "I translated the text instead"}},
					},
				},
			},
		}
		_, _, err := extractImageFromResponse(resp)
		if err == nil {
			t.Fatal("expected error for text-only response")
		}
		if !strings.Contains(err.Error(), "STOP") || !strings.Contains(err.Error(), "I translated the text instead") {
			t.Errorf("expected finishReason and text snippet, got %v", err)
		}
		if !isRetryableError(context.Background(), err) {
			t.Error("expected retryable error for text-only response")
		}
	})

	t.Run("MAX_TOKENS with no image returns maxTokensDegradableError", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonMaxTokens,
					Content: &genai.Content{
						Parts: []*genai.Part{{Text: "thinking overflow", Thought: true}},
					},
				},
			},
		}
		_, _, err := extractImageFromResponse(resp)
		if err == nil {
			t.Fatal("expected error for MAX_TOKENS without image")
		}
		var maxTok *maxTokensDegradableError
		if !errors.As(err, &maxTok) {
			t.Errorf("expected maxTokensDegradableError, got %T: %v", err, err)
		}
		if isRetryableError(context.Background(), err) {
			t.Error("MAX_TOKENS without image should degrade immediately instead of identical retry")
		}
		if isNonDegradableError(context.Background(), err) {
			t.Error("MAX_TOKENS without image must be degradable")
		}
	})

	t.Run("MAX_TOKENS with nil content returns maxTokensDegradableError", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{FinishReason: genai.FinishReasonMaxTokens},
			},
		}
		_, _, err := extractImageFromResponse(resp)
		var maxTok *maxTokensDegradableError
		if !errors.As(err, &maxTok) {
			t.Errorf("expected maxTokensDegradableError, got %T: %v", err, err)
		}
	})

	t.Run("skips thought part and returns inline image data", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{
							{Text: "thinking...", Thought: true},
							{InlineData: &genai.Blob{Data: []byte("img-bytes")}},
						},
					},
				},
			},
		}
		data, mimeOut, err := extractImageFromResponse(resp)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(data) != "img-bytes" || mimeOut != "image/png" {
			t.Errorf("got (%q, %q), want (img-bytes, image/png)", string(data), mimeOut)
		}
	})
}

func TestClientSetImageSize(t *testing.T) {
	c, err := NewClient(context.Background(), "test-key")
	if err != nil {
		t.Fatalf("NewClient unexpected error: %v", err)
	}
	if got := c.ImageSize(); got != DefaultImageSize {
		t.Fatalf("default ImageSize() = %q, want %q", got, DefaultImageSize)
	}

	for _, valid := range []string{"1K", "2k", " 4K "} {
		if err := c.SetImageSize(valid); err != nil {
			t.Errorf("SetImageSize(%q) unexpected error: %v", valid, err)
		}
	}
	if got := c.ImageSize(); got != "4K" {
		t.Errorf("ImageSize() after setting 4K = %q, want 4K", got)
	}

	if err := c.SetImageSize("8K"); err == nil {
		t.Error("SetImageSize(\"8K\") expected error, got nil")
	}
	if got := c.ImageSize(); got != "4K" {
		t.Errorf("ImageSize() should remain unchanged after invalid input, got %q", got)
	}
}

func TestParseVerificationJSON(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    Verification
		wantErr bool
	}{
		{
			name: "passing verification",
			raw:  `{"has_chinese_text": false, "preserves_content": true, "reason": "all elements preserved"}`,
			want: Verification{HasChineseText: false, PreservesContent: true, Reason: "all elements preserved"},
		},
		{
			name: "still has Chinese text",
			raw:  `{"has_chinese_text": true, "preserves_content": true, "reason": "Chinese label remains"}`,
			want: Verification{HasChineseText: true, PreservesContent: true, Reason: "Chinese label remains"},
		},
		{
			name: "missing content",
			raw:  `{"has_chinese_text": false, "preserves_content": false, "reason": "right sidebar removed"}`,
			want: Verification{HasChineseText: false, PreservesContent: false, Reason: "right sidebar removed"},
		},
		{
			name: "garbled text detected",
			raw:  `{"has_chinese_text": false, "preserves_content": true, "has_garbled_text": true, "has_cropped_text": false, "reason": "repeated words 'tryou to'"}`,
			want: Verification{HasChineseText: false, PreservesContent: true, HasGarbledText: true, HasCroppedText: false, Reason: "repeated words 'tryou to'"},
		},
		{
			name: "cropped text detected",
			raw:  `{"has_chinese_text": false, "preserves_content": true, "has_garbled_text": false, "has_cropped_text": true, "reason": "right pane clipped"}`,
			want: Verification{HasChineseText: false, PreservesContent: true, HasGarbledText: false, HasCroppedText: true, Reason: "right pane clipped"},
		},
		{
			name: "wrapped in json markdown fence",
			raw:  "```json\n{\"has_chinese_text\": false, \"preserves_content\": true, \"reason\": \"ok\"}\n```",
			want: Verification{HasChineseText: false, PreservesContent: true, Reason: "ok"},
		},
		{
			name:    "invalid json returns error",
			raw:     `not valid json`,
			wantErr: true,
		},
		{
			name:    "empty response returns error",
			raw:     "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseVerificationJSON(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseVerificationJSON(%q) expected error, got nil (%+v)", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseVerificationJSON(%q) unexpected error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("parseVerificationJSON(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestVerificationPassed(t *testing.T) {
	tests := []struct {
		name string
		v    Verification
		want bool
	}{
		{"clean pass", Verification{PreservesContent: true}, true},
		{"has Chinese text", Verification{HasChineseText: true, PreservesContent: true}, false},
		{"lost content", Verification{PreservesContent: false}, false},
		{"has garbled text", Verification{PreservesContent: true, HasGarbledText: true}, false},
		{"has cropped text", Verification{PreservesContent: true, HasCroppedText: true}, false},
		{"all defects", Verification{HasChineseText: true, PreservesContent: false, HasGarbledText: true, HasCroppedText: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.v.Passed(); got != tt.want {
				t.Errorf("Verification%+v.Passed() = %v, want %v", tt.v, got, tt.want)
			}
		})
	}
}

func TestClientImageRetryDegradationAndTimeout(t *testing.T) {
	t.Run("DetectChineseText retries 429 with Retry-After and sends schema", func(t *testing.T) {
		var calls atomic.Int32
		var sawSchema, sawMaxTokens bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			var reqBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err == nil {
				if genCfg, ok := reqBody["generationConfig"].(map[string]any); ok {
					if _, hasSchema := genCfg["responseSchema"]; hasSchema {
						sawSchema = true
					}
					if _, hasMax := genCfg["maxOutputTokens"]; hasMax {
						sawMaxTokens = true
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role":  "model",
							"parts": []map[string]any{{"text": `{"has_chinese_text": true, "chinese_char_count": 42}`}},
						},
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewClientWithConfig(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL, APIVersion: "v1beta"},
		})
		if err != nil {
			t.Fatalf("NewClientWithConfig: %v", err)
		}
		var slept []time.Duration
		c.SetRetryConfig(3, time.Millisecond)
		c.SetSleepFunc(func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		})

		det, err := c.DetectChineseText(context.Background(), []byte("fake"), "image/png")
		if err != nil {
			t.Fatalf("DetectChineseText unexpected error: %v", err)
		}
		if !det.HasChinese || det.ChineseChars != 42 {
			t.Errorf("got detection %+v, want HasChinese=true ChineseChars=42", det)
		}
		if calls.Load() != 2 {
			t.Errorf("expected 2 calls, got %d", calls.Load())
		}
		if len(slept) != 1 || slept[0] != 3*time.Second {
			t.Errorf("expected Retry-After sleep of 3s, got %v", slept)
		}
		if !sawSchema || !sawMaxTokens {
			t.Errorf("expected responseSchema=%v and maxOutputTokens=%v", sawSchema, sawMaxTokens)
		}
	})

	t.Run("DetectChineseText returns error on invalid JSON instead of silent false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role":  "model",
							"parts": []map[string]any{{"text": `{"has_chinese_text": tru`}},
						},
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewClientWithConfig(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL, APIVersion: "v1beta"},
		})
		if err != nil {
			t.Fatalf("NewClientWithConfig: %v", err)
		}
		c.SetRetryConfig(2, 0)
		c.SetSleepFunc(func(_ context.Context, _ time.Duration) error { return nil })

		_, err = c.DetectChineseText(context.Background(), []byte("fake"), "image/png")
		if err == nil {
			t.Fatal("expected error for truncated JSON, got nil")
		}
	})

	t.Run("TranslateImageWithFeedback degrades 2K to 1K and includes feedback", func(t *testing.T) {
		var seenSizes []string
		var sawFeedback bool
		imgPayload := base64.StdEncoding.EncodeToString([]byte("translated-png"))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var reqBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err == nil {
				raw, _ := json.Marshal(reqBody)
				if strings.Contains(string(raw), "missing sidebar") {
					sawFeedback = true
				}
				size := ""
				if genCfg, ok := reqBody["generationConfig"].(map[string]any); ok {
					if imgCfg, ok := genCfg["imageConfig"].(map[string]any); ok {
						if s, ok := imgCfg["imageSize"].(string); ok {
							size = s
						}
					}
				}
				seenSizes = append(seenSizes, size)
				w.Header().Set("Content-Type", "application/json")
				if size == "2K" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":400,"message":"2K unsupported","status":"INVALID_ARGUMENT"}}`))
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"inlineData": map[string]any{"mimeType": "image/png", "data": imgPayload}},
							},
						},
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewClientWithConfig(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL, APIVersion: "v1beta"},
		})
		if err != nil {
			t.Fatalf("NewClientWithConfig: %v", err)
		}
		c.SetRetryConfig(1, 0)
		c.SetSleepFunc(func(_ context.Context, _ time.Duration) error { return nil })

		largePNG := makeTestPNG(t, 1400, 1000)
		got, outMIME, err := c.TranslateImageWithFeedback(context.Background(), largePNG, "image/png", "missing sidebar")
		if err != nil {
			t.Fatalf("TranslateImageWithFeedback unexpected error: %v", err)
		}
		if string(got) != "translated-png" || outMIME != "image/png" {
			t.Errorf("got (%q, %q), want (translated-png, image/png)", string(got), outMIME)
		}
		if !sawFeedback {
			t.Error("expected feedback text to be included in prompt")
		}
		if len(seenSizes) != 2 || seenSizes[0] != "2K" || seenSizes[1] != "1K" {
			t.Errorf("expected size degradation [2K, 1K], got %v", seenSizes)
		}
	})

	t.Run("DetectChineseText respects per-call timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer srv.Close()

		c, err := NewClientWithConfig(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL, APIVersion: "v1beta"},
		})
		if err != nil {
			t.Fatalf("NewClientWithConfig: %v", err)
		}
		c.SetRetryConfig(1, 0)
		c.SetImageTimeouts(50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond)

		_, err = c.DetectChineseText(context.Background(), []byte("fake"), "image/png")
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected DeadlineExceeded error, got %v", err)
		}
	})

	t.Run("TranslateImageWithFeedback degrades prompt and size immediately on MAX_TOKENS", func(t *testing.T) {
		type seenReq struct {
			size   string
			prompt string
		}
		var seen []seenReq
		imgPayload := base64.StdEncoding.EncodeToString([]byte("degraded-png"))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)

			var req seenReq
			if genCfg, ok := reqBody["generationConfig"].(map[string]any); ok {
				if imgCfg, ok := genCfg["imageConfig"].(map[string]any); ok {
					if s, ok := imgCfg["imageSize"].(string); ok {
						req.size = s
					}
				}
			}
			if contents, ok := reqBody["contents"].([]any); ok && len(contents) > 0 {
				if c0, ok := contents[0].(map[string]any); ok {
					if parts, ok := c0["parts"].([]any); ok {
						for _, p := range parts {
							if pm, ok := p.(map[string]any); ok {
								if txt, ok := pm["text"].(string); ok {
									req.prompt = txt
								}
							}
						}
					}
				}
			}
			seen = append(seen, req)

			w.Header().Set("Content-Type", "application/json")
			if len(seen) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"candidates": []map[string]any{
						{
							"finishReason": "MAX_TOKENS",
							"content": map[string]any{
								"role":  "model",
								"parts": []map[string]any{{"text": "thinking...", "thought": true}},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"inlineData": map[string]any{"mimeType": "image/png", "data": imgPayload}},
							},
						},
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewClientWithConfig(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL, APIVersion: "v1beta"},
		})
		if err != nil {
			t.Fatalf("NewClientWithConfig: %v", err)
		}
		// Even with maxRetries=3, MAX_TOKENS must NOT repeat the identical request.
		c.SetRetryConfig(3, 0)
		c.SetSleepFunc(func(_ context.Context, _ time.Duration) error { return nil })

		largePNG := makeTestPNG(t, 1600, 900)
		got, outMIME, err := c.TranslateImageWithFeedback(context.Background(), largePNG, "image/png", "fix cropped pane")
		if err != nil {
			t.Fatalf("TranslateImageWithFeedback unexpected error: %v", err)
		}
		if string(got) != "degraded-png" || outMIME != "image/png" {
			t.Errorf("got (%q, %q), want (degraded-png, image/png)", string(got), outMIME)
		}
		if len(seen) != 2 {
			t.Fatalf("expected exactly 2 calls (no identical retry on MAX_TOKENS), got %d", len(seen))
		}
		if seen[0].size != "2K" || seen[1].size != "1K" {
			t.Errorf("expected size degradation [2K -> 1K], got [%q -> %q]", seen[0].size, seen[1].size)
		}
		if len(seen[1].prompt) >= len(seen[0].prompt) {
			t.Errorf("expected degraded prompt to be shorter: len(%d) >= len(%d)", len(seen[1].prompt), len(seen[0].prompt))
		}
		if !strings.Contains(seen[1].prompt, "fix cropped pane") {
			t.Errorf("expected feedback preserved in compact prompt, got %q", seen[1].prompt)
		}
	})
}
