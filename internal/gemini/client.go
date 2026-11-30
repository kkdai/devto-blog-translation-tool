package gemini

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/genai"
)

const (
	// DefaultTextModel is the default Gemini model used for text translation and verification.
	DefaultTextModel = "gemini-4-neon"
	// DefaultImageModel is the default Gemini model used for translating images.
	DefaultImageModel = "gemini-3-pro-image"
	// DefaultImageSize is the default output resolution for translated images.
	DefaultImageSize = "2K"
)

// Client represents a Gemini API client.
// It holds a single reusable google.golang.org/genai client shared across text and image operations.
type Client struct {
	genaiClient *genai.Client
	model       string
	imageModel  string
	imageSize   string
}

// NewClient creates a new Gemini API client backed by a single reusable *genai.Client.
func NewClient(ctx context.Context, apiKey string) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("gemini API key must not be empty")
	}

	return newClientWithConfig(ctx, &genai.ClientConfig{
		APIKey:      apiKey,
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
	})
}

func newClientWithConfig(ctx context.Context, cfg *genai.ClientConfig) (*Client, error) {
	genaiClient, err := genai.NewClient(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create Gemini client: %w", err)
	}

	return &Client{
		genaiClient: genaiClient,
		model:       DefaultTextModel,
		imageModel:  DefaultImageModel,
		imageSize:   DefaultImageSize,
	}, nil
}

func (c *Client) sdkClient() (*genai.Client, error) {
	if c == nil || c.genaiClient == nil {
		return nil, errors.New("gemini client is not initialized")
	}
	return c.genaiClient, nil
}

// SetTextModel overrides the Gemini model used for text translation and image verification.
func (c *Client) SetTextModel(model string) {
	if model != "" {
		c.model = model
	}
}

// TextModel returns the configured Gemini model used for text translation and image verification.
func (c *Client) TextModel() string {
	return c.model
}

// SetImageModel overrides the Gemini model used for image generation.
func (c *Client) SetImageModel(model string) {
	if model != "" {
		c.imageModel = model
	}
}

// ImageModel returns the configured Gemini model used for image generation.
func (c *Client) ImageModel() string {
	return c.imageModel
}

// SetImageSize overrides the output image size ("1K", "2K", or "4K").
// Returns an error and leaves the current size unchanged if the value is invalid.
func (c *Client) SetImageSize(size string) error {
	normalized := strings.ToUpper(strings.TrimSpace(size))
	switch normalized {
	case "1K", "2K", "4K":
		c.imageSize = normalized
		return nil
	default:
		return fmt.Errorf("unsupported image size %q (allowed: 1K, 2K, 4K)", size)
	}
}

// ImageSize returns the configured output image size.
func (c *Client) ImageSize() string {
	if c.imageSize == "" {
		return DefaultImageSize
	}
	return c.imageSize
}

// retryOnceOnMaxTokens runs attempt and, if it fails with retryable == true
// (e.g., hit MaxOutputTokens or returned empty content), retries it once.
func retryOnceOnMaxTokens(attempt func() (result string, retryable bool, err error)) (string, error) {
	result, retryable, err := attempt()
	if err == nil {
		return result, nil
	}
	if !retryable {
		return "", err
	}
	fmt.Println("⚠️ hit MaxOutputTokens, retrying once...")
	result, _, err = attempt()
	return result, err
}

func newTextGenerationConfig(maxOutputTokens int32) *genai.GenerateContentConfig {
	return &genai.GenerateContentConfig{
		Temperature:     genai.Ptr[float32](0.3), // Lower temperature for more consistent translations
		TopP:            genai.Ptr[float32](0.95),
		TopK:            genai.Ptr[float32](40),
		MaxOutputTokens: maxOutputTokens,
	}
}

// extractTextParts concatenates all non-Thought text parts from the first candidate.
func extractTextParts(resp *genai.GenerateContentResponse) string {
	if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil || resp.Candidates[0].Content == nil {
		return ""
	}

	var b strings.Builder
	for _, part := range resp.Candidates[0].Content.Parts {
		if part == nil || part.Thought || part.Text == "" {
			continue
		}
		b.WriteString(part.Text)
	}
	return b.String()
}

func parseTextResponse(resp *genai.GenerateContentResponse, maxTokensErrMsg string) (string, bool, error) {
	if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil {
		return "", true, errors.New("no translation generated")
	}

	cand := resp.Candidates[0]
	if cand.FinishReason == genai.FinishReasonMaxTokens {
		return "", true, errors.New(maxTokensErrMsg)
	}

	if cand.Content == nil || len(cand.Content.Parts) == 0 {
		return "", true, errors.New("no translation generated")
	}

	translatedText := extractTextParts(resp)
	if strings.TrimSpace(translatedText) == "" {
		return "", true, errors.New("no translation generated")
	}

	return translatedText, false, nil
}

func (c *Client) generateTranslationOnce(ctx context.Context, prompt string, config *genai.GenerateContentConfig, maxTokensErrMsg string) (string, bool, error) {
	client, err := c.sdkClient()
	if err != nil {
		return "", false, err
	}

	resp, err := client.Models.GenerateContent(ctx, c.model, genai.Text(prompt), config)
	if err != nil {
		return "", false, fmt.Errorf("failed to generate translation: %w", err)
	}

	return parseTextResponse(resp, maxTokensErrMsg)
}

// Translate translates text to English using Gemini
func (c *Client) Translate(ctx context.Context, text string) (string, error) {
	// gemini-4-neon is a thinking model: internal reasoning tokens
	// count against MaxOutputTokens. Long articles easily exhaust a small
	// budget, so allow generous headroom. Billing is on tokens actually used,
	// so a high ceiling has no cost downside.
	config := newTextGenerationConfig(65536)

	prompt := fmt.Sprintf(`Translate the following text to English.
If the text is already in English, return it as-is.
Preserve all markdown formatting, code blocks, links, and technical terms.
Only translate the readable text content, not code or technical identifiers.

Text to translate:
%s

Translated text:`, text)

	return retryOnceOnMaxTokens(func() (string, bool, error) {
		return c.generateTranslationOnce(ctx, prompt, config, "translation truncated: hit MaxOutputTokens (increase the limit or split the content)")
	})
}

// TranslateTitle translates a title to English
func (c *Client) TranslateTitle(ctx context.Context, title string) (string, error) {
	// gemini-4-neon is a thinking model: internal reasoning tokens count
	// against MaxOutputTokens. Even 4096 can be exhausted by thinking on
	// short title tasks, truncating the output mid-way, so allow 16384.
	// Billing is on tokens actually used, so a high ceiling has no cost downside.
	config := newTextGenerationConfig(16384)

	prompt := fmt.Sprintf(`Translate this article title to English.
If it's already in English, return it as-is.
Keep it concise and natural.
Only return the translated title, nothing else.

Title: %s

Translated title:`, title)

	return retryOnceOnMaxTokens(func() (string, bool, error) {
		return c.generateTranslationOnce(ctx, prompt, config, "title translation truncated: hit MaxOutputTokens (thinking model consumed the token budget)")
	})
}

// ShortenTitle rewrites an English title so that it fits within maxLen characters.
func (c *Client) ShortenTitle(ctx context.Context, title string, maxLen int) (string, error) {
	// gemini-4-neon is a thinking model: internal reasoning tokens count
	// against MaxOutputTokens. Even 4096 can be exhausted by thinking on
	// title shortening, so allow 16384. Billing is on tokens actually used,
	// so a high ceiling has no cost downside.
	config := newTextGenerationConfig(16384)

	prompt := fmt.Sprintf(`Rewrite the following English article title so that it is %d characters or fewer (including spaces and punctuation).
Preserve any leading bracketed prefix tag (e.g., [Notes], [Tech]) and the key information.
Keep it concise, natural, and complete.
Only return the shortened title, nothing else.

Title: %s

Shortened title:`, maxLen, title)

	return retryOnceOnMaxTokens(func() (string, bool, error) {
		return c.generateTranslationOnce(ctx, prompt, config, "title shortening truncated: hit MaxOutputTokens (thinking model consumed the token budget)")
	})
}
