package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestNewClient(t *testing.T) {
	t.Run("valid api key initializes reusable genai client", func(t *testing.T) {
		c, err := NewClient(context.Background(), "test-key")
		if err != nil {
			t.Fatalf("NewClient unexpected error: %v", err)
		}
		if c.genaiClient == nil {
			t.Fatal("expected non-nil genaiClient")
		}
	})

	t.Run("empty api key returns error", func(t *testing.T) {
		if _, err := NewClient(context.Background(), "   "); err == nil {
			t.Fatal("expected error for empty api key, got nil")
		}
	})
}

func TestClientModels(t *testing.T) {
	c, err := NewClient(context.Background(), "test-key")
	if err != nil {
		t.Fatalf("NewClient unexpected error: %v", err)
	}
	if got := c.TextModel(); got != DefaultTextModel {
		t.Errorf("default TextModel() = %q, want %q", got, DefaultTextModel)
	}
	if DefaultTextModel != "gemini-4-neon" {
		t.Errorf("DefaultTextModel = %q, want %q", DefaultTextModel, "gemini-4-neon")
	}
	if got := c.ImageModel(); got != DefaultImageModel {
		t.Errorf("default ImageModel() = %q, want %q", got, DefaultImageModel)
	}
	if DefaultImageModel != "gemini-3-pro-image" {
		t.Errorf("DefaultImageModel = %q, want %q", DefaultImageModel, "gemini-3-pro-image")
	}

	c.SetTextModel("custom-text-model")
	if got := c.TextModel(); got != "custom-text-model" {
		t.Errorf("TextModel() after SetTextModel = %q, want %q", got, "custom-text-model")
	}

	c.SetTextModel("")
	if got := c.TextModel(); got != "custom-text-model" {
		t.Errorf("TextModel() after empty SetTextModel = %q, want %q", got, "custom-text-model")
	}

	c.SetImageModel("custom-image-model")
	if got := c.ImageModel(); got != "custom-image-model" {
		t.Errorf("ImageModel() after SetImageModel = %q, want %q", got, "custom-image-model")
	}

	c.SetImageModel("")
	if got := c.ImageModel(); got != "custom-image-model" {
		t.Errorf("ImageModel() after empty SetImageModel = %q, want %q", got, "custom-image-model")
	}
}

func TestExtractTextParts(t *testing.T) {
	tests := []struct {
		name string
		resp *genai.GenerateContentResponse
		want string
	}{
		{
			name: "nil response",
			resp: nil,
			want: "",
		},
		{
			name: "empty candidates",
			resp: &genai.GenerateContentResponse{},
			want: "",
		},
		{
			name: "nil candidate",
			resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{nil},
			},
			want: "",
		},
		{
			name: "nil content",
			resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: nil}},
			},
			want: "",
		},
		{
			name: "single text part",
			resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Parts: []*genai.Part{{Text: "Hello world"}},
						},
					},
				},
			},
			want: "Hello world",
		},
		{
			name: "multiple text parts concatenated",
			resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Parts: []*genai.Part{
								{Text: "Hello "},
								{Text: "world!"},
							},
						},
					},
				},
			},
			want: "Hello world!",
		},
		{
			name: "filters thought parts and nil parts",
			resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Parts: []*genai.Part{
								{Text: "internal reasoning...", Thought: true},
								nil,
								{Text: "Translated "},
								{Text: "more thinking...", Thought: true},
								{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{1, 2, 3}}},
								{Text: "output"},
							},
						},
					},
				},
			},
			want: "Translated output",
		},
		{
			name: "only thought parts returns empty",
			resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Parts: []*genai.Part{
								{Text: "just thinking", Thought: true},
							},
						},
					},
				},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractTextParts(tt.resp); got != tt.want {
				t.Errorf("extractTextParts() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseTextResponse(t *testing.T) {
	const maxTokensMsg = "hit max tokens"

	t.Run("extracts non-thought text across multiple parts", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{
							{Text: "thinking step", Thought: true},
							{Text: "Part 1 "},
							{Text: "Part 2"},
						},
					},
				},
			},
		}
		got, retryable, err := parseTextResponse(resp, maxTokensMsg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if retryable {
			t.Error("expected retryable=false")
		}
		if got != "Part 1 Part 2" {
			t.Errorf("got %q, want %q", got, "Part 1 Part 2")
		}
	})

	t.Run("max tokens returns retryable error", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonMaxTokens,
					Content: &genai.Content{
						Parts: []*genai.Part{{Text: "partial"}},
					},
				},
			},
		}
		_, retryable, err := parseTextResponse(resp, maxTokensMsg)
		if err == nil || err.Error() != maxTokensMsg {
			t.Fatalf("err = %v, want %q", err, maxTokensMsg)
		}
		if !retryable {
			t.Error("expected retryable=true")
		}
	})

	t.Run("only thought parts returns retryable no translation error", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{{Text: "hidden thought", Thought: true}},
					},
				},
			},
		}
		_, retryable, err := parseTextResponse(resp, maxTokensMsg)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !retryable {
			t.Error("expected retryable=true")
		}
	})

	t.Run("whitespace-only output returns retryable error", func(t *testing.T) {
		resp := &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{{Text: "   \n\t  "}},
					},
				},
			},
		}
		_, retryable, err := parseTextResponse(resp, maxTokensMsg)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !retryable {
			t.Error("expected retryable=true")
		}
	})
}

func TestClientTextAndImageReuseSingleSDKClient(t *testing.T) {
	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")

		switch n {
		case 1:
			// First Translate attempt hits MAX_TOKENS to verify retry-once behavior.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "MAX_TOKENS",
						"content": map[string]any{
							"role":  "model",
							"parts": []map[string]any{{"text": "partial"}},
						},
					},
				},
			})
		case 2:
			// Second Translate attempt succeeds with a Thought part + two text parts.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"text": "let me think...", "thought": true},
								{"text": "Hello "},
								{"text": "World"},
							},
						},
					},
				},
			})
		case 3:
			// TranslateTitle response.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"text": "Translated Title"},
							},
						},
					},
				},
			})
		case 4:
			// ShortenTitle response.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"text": "Short Title"},
							},
						},
					},
				},
			})
		case 5:
			// DetectChineseText response.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"text": "reasoning", "thought": true},
								{"text": `{"has_chinese_text": true, "chinese_char_count": 7}`},
							},
						},
					},
				},
			})
		default:
			t.Errorf("unexpected HTTP call #%d to %s", n, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c, err := newClientWithConfig(ctx, &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: srv.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL:    srv.URL,
			APIVersion: "v1beta",
		},
	})
	if err != nil {
		t.Fatalf("newClientWithConfig failed: %v", err)
	}
	initialSDKClient := c.genaiClient

	translated, err := c.Translate(ctx, "你好世界")
	if err != nil {
		t.Fatalf("Translate() error = %v", err)
	}
	if translated != "Hello World" {
		t.Errorf("Translate() = %q, want %q", translated, "Hello World")
	}

	title, err := c.TranslateTitle(ctx, "標題")
	if err != nil {
		t.Fatalf("TranslateTitle() error = %v", err)
	}
	if title != "Translated Title" {
		t.Errorf("TranslateTitle() = %q, want %q", title, "Translated Title")
	}

	shortTitle, err := c.ShortenTitle(ctx, "A Very Long Translated Title", 20)
	if err != nil {
		t.Fatalf("ShortenTitle() error = %v", err)
	}
	if shortTitle != "Short Title" {
		t.Errorf("ShortenTitle() = %q, want %q", shortTitle, "Short Title")
	}

	det, err := c.DetectChineseText(ctx, []byte("fake-image"), "image/png")
	if err != nil {
		t.Fatalf("DetectChineseText() error = %v", err)
	}
	if !det.HasChinese || det.ChineseChars != 7 {
		t.Errorf("DetectChineseText() = %+v, want {HasChinese:true ChineseChars:7}", det)
	}

	if c.genaiClient != initialSDKClient {
		t.Error("expected genaiClient pointer to remain unchanged across calls")
	}
	if got := callCount.Load(); got != 5 {
		t.Errorf("total HTTP calls = %d, want 5", got)
	}
}

func TestUninitializedClientReturnsError(t *testing.T) {
	c := &Client{}
	ctx := context.Background()

	if _, err := c.Translate(ctx, "hello"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Errorf("Translate() err = %v, want not initialized error", err)
	}
	if _, err := c.DetectChineseText(ctx, []byte("img"), "image/png"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Errorf("DetectChineseText() err = %v, want not initialized error", err)
	}
}

func TestRetryOnceOnMaxTokens(t *testing.T) {
	t.Run("first attempt succeeds", func(t *testing.T) {
		calls := 0
		got, err := retryOnceOnMaxTokens(func() (string, bool, error) {
			calls++
			return "translated text", false, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "translated text" {
			t.Errorf("got %q, want %q", got, "translated text")
		}
		if calls != 1 {
			t.Errorf("expected 1 call, got %d", calls)
		}
	})

	t.Run("first attempt fails retryable, second succeeds", func(t *testing.T) {
		calls := 0
		got, err := retryOnceOnMaxTokens(func() (string, bool, error) {
			calls++
			if calls == 1 {
				return "", true, errors.New("translation truncated: hit MaxOutputTokens")
			}
			return "translated on retry", false, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "translated on retry" {
			t.Errorf("got %q, want %q", got, "translated on retry")
		}
		if calls != 2 {
			t.Errorf("expected 2 calls, got %d", calls)
		}
	})

	t.Run("both attempts fail retryable", func(t *testing.T) {
		calls := 0
		wantErr := errors.New("translation truncated: hit MaxOutputTokens")
		_, err := retryOnceOnMaxTokens(func() (string, bool, error) {
			calls++
			return "", true, wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if calls != 2 {
			t.Errorf("expected 2 calls, got %d", calls)
		}
	})

	t.Run("non-retryable error does not retry", func(t *testing.T) {
		calls := 0
		wantErr := errors.New("invalid api key")
		_, err := retryOnceOnMaxTokens(func() (string, bool, error) {
			calls++
			return "", false, wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if calls != 1 {
			t.Errorf("expected 1 call, got %d", calls)
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		header string
		want   time.Duration
		wantOK bool
	}{
		{name: "empty", header: "", want: 0, wantOK: false},
		{name: "whitespace only", header: "   \t ", want: 0, wantOK: false},
		{name: "positive seconds", header: "5", want: 5 * time.Second, wantOK: true},
		{name: "trimmed positive seconds", header: " 12 ", want: 12 * time.Second, wantOK: true},
		{name: "zero seconds", header: "0", want: 0, wantOK: false},
		{name: "negative seconds", header: "-3", want: 0, wantOK: false},
		{
			name:   "future HTTP-date",
			header: now.Add(15 * time.Second).Format(http.TimeFormat),
			want:   15 * time.Second,
			wantOK: true,
		},
		{
			name:   "equal HTTP-date",
			header: now.Format(http.TimeFormat),
			want:   0,
			wantOK: false,
		},
		{
			name:   "past HTTP-date",
			header: now.Add(-10 * time.Second).Format(http.TimeFormat),
			want:   0,
			wantOK: false,
		},
		{name: "invalid value", header: "not-a-valid-header", want: 0, wantOK: false},
		{name: "float seconds invalid", header: "1.5", want: 0, wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tt.header, now)
			if ok != tt.wantOK || got != tt.want {
				t.Errorf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tt.header, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestBackoffDelay(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	t.Run("uses Retry-After seconds within cap", func(t *testing.T) {
		c := &Client{retryBaseDelay: 2 * time.Second, now: func() time.Time { return fixedNow }}
		if got := c.backoffDelay(1, "7"); got != 7*time.Second {
			t.Errorf("backoffDelay = %v, want 7s", got)
		}
	})

	t.Run("uses Retry-After HTTP-date within cap", func(t *testing.T) {
		c := &Client{retryBaseDelay: 2 * time.Second, now: func() time.Time { return fixedNow }}
		hdr := fixedNow.Add(10 * time.Second).Format(http.TimeFormat)
		if got := c.backoffDelay(1, hdr); got != 10*time.Second {
			t.Errorf("backoffDelay = %v, want 10s", got)
		}
	})

	t.Run("caps Retry-After at defaultMaxRetryAfter", func(t *testing.T) {
		c := &Client{retryBaseDelay: 2 * time.Second, now: func() time.Time { return fixedNow }}
		if got := c.backoffDelay(1, "300"); got != defaultMaxRetryAfter {
			t.Errorf("backoffDelay = %v, want %v", got, defaultMaxRetryAfter)
		}
	})

	t.Run("zero base delay returns zero without Retry-After", func(t *testing.T) {
		c := &Client{retryBaseDelay: 0, now: func() time.Time { return fixedNow }}
		if got := c.backoffDelay(1, ""); got != 0 {
			t.Errorf("backoffDelay = %v, want 0", got)
		}
	})

	t.Run("exponential backoff with 0..25% jitter and fallback on invalid Retry-After", func(t *testing.T) {
		c := &Client{retryBaseDelay: 100 * time.Millisecond, now: func() time.Time { return fixedNow }}
		for attempt, wantMin := range map[int]time.Duration{
			1: 100 * time.Millisecond,
			2: 200 * time.Millisecond,
			3: 400 * time.Millisecond,
		} {
			wantMax := wantMin + wantMin/4
			got := c.backoffDelay(attempt, "invalid")
			if got < wantMin || got >= wantMax {
				t.Errorf("attempt %d: backoffDelay = %v, want in [%v, %v)", attempt, got, wantMin, wantMax)
			}
		}
	})

	t.Run("exponential backoff capped at defaultMaxRetryAfter plus jitter", func(t *testing.T) {
		c := &Client{retryBaseDelay: 2 * time.Second, now: func() time.Time { return fixedNow }}
		got := c.backoffDelay(10, "")
		maxWithJitter := defaultMaxRetryAfter + defaultMaxRetryAfter/4
		if got < defaultMaxRetryAfter || got >= maxWithJitter {
			t.Errorf("backoffDelay(10) = %v, want in [%v, %v)", got, defaultMaxRetryAfter, maxWithJitter)
		}
	})
}

type fakeNetError struct {
	msg     string
	timeout bool
}

func (e fakeNetError) Error() string   { return e.msg }
func (e fakeNetError) Timeout() bool   { return e.timeout }
func (e fakeNetError) Temporary() bool { return true }

func TestIsRetryableError(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{name: "nil error", ctx: context.Background(), err: nil, want: false},
		{name: "canceled context", ctx: canceledCtx, err: &retryableError{err: errors.New("transient")}, want: false},
		{name: "nonDegradableError", ctx: context.Background(), err: &nonDegradableError{err: errors.New("safety")}, want: false},
		{name: "wrapped nonDegradableError", ctx: context.Background(), err: fmt.Errorf("wrap: %w", &nonDegradableError{err: errors.New("safety")}), want: false},
		{name: "retryableError", ctx: context.Background(), err: &retryableError{err: errors.New("retry me")}, want: true},
		{name: "APIError 429", ctx: context.Background(), err: genai.APIError{Code: http.StatusTooManyRequests}, want: true},
		{name: "APIError 500", ctx: context.Background(), err: genai.APIError{Code: http.StatusInternalServerError}, want: true},
		{name: "APIError 502", ctx: context.Background(), err: genai.APIError{Code: http.StatusBadGateway}, want: true},
		{name: "APIError 503", ctx: context.Background(), err: genai.APIError{Code: http.StatusServiceUnavailable}, want: true},
		{name: "APIError 504", ctx: context.Background(), err: genai.APIError{Code: http.StatusGatewayTimeout}, want: true},
		{name: "APIError 400", ctx: context.Background(), err: genai.APIError{Code: http.StatusBadRequest}, want: false},
		{name: "APIError 401", ctx: context.Background(), err: genai.APIError{Code: http.StatusUnauthorized}, want: false},
		{name: "APIError 403", ctx: context.Background(), err: genai.APIError{Code: http.StatusForbidden}, want: false},
		{name: "APIError 404", ctx: context.Background(), err: genai.APIError{Code: http.StatusNotFound}, want: false},
		{name: "DeadlineExceeded", ctx: context.Background(), err: fmt.Errorf("call failed: %w", context.DeadlineExceeded), want: true},
		{name: "io.EOF", ctx: context.Background(), err: io.EOF, want: true},
		{name: "io.ErrUnexpectedEOF", ctx: context.Background(), err: io.ErrUnexpectedEOF, want: true},
		{name: "net.Error", ctx: context.Background(), err: fakeNetError{msg: "connection reset", timeout: true}, want: true},
		{name: "generic non-retryable error", ctx: context.Background(), err: errors.New("bad input"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRetryableError(tt.ctx, tt.err); got != tt.want {
				t.Errorf("isRetryableError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
