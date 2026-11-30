package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
