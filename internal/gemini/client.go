package gemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
)

const (
	// DefaultTextModel is the default Gemini model used for text translation and verification.
	DefaultTextModel = "gemini-4-neon"
	// DefaultImageModel is the default Gemini model used for translating images.
	DefaultImageModel = "gemini-3-pro-image"
	// DefaultImageSize is the default output resolution for translated images.
	DefaultImageSize = "2K"

	defaultImageMaxRetries   = 3
	defaultRetryBaseDelay    = 2 * time.Second
	defaultMaxRetryAfter     = 60 * time.Second
	defaultHTTPClientTimeout = 180 * time.Second
	defaultDetectTimeout     = 60 * time.Second
	defaultGenerateTimeout   = 120 * time.Second
	defaultVerifyTimeout     = 60 * time.Second
)

// Client represents a Gemini API client.
// It holds a single reusable google.golang.org/genai client shared across text and image operations.
type Client struct {
	genaiClient     *genai.Client
	model           string
	imageModel      string
	imageSize       string
	maxRetries      int
	retryBaseDelay  time.Duration
	detectTimeout   time.Duration
	generateTimeout time.Duration
	verifyTimeout   time.Duration
	sleep           func(ctx context.Context, d time.Duration) error
	now             func() time.Time
}

type retryAfterKey struct{}

type retryAfterBox struct {
	mu    sync.Mutex
	value string
}

func (b *retryAfterBox) set(v string) {
	b.mu.Lock()
	b.value = v
	b.mu.Unlock()
}

func (b *retryAfterBox) get() string {
	b.mu.Lock()
	v := b.value
	b.mu.Unlock()
	return v
}

// retryAfterTransport wraps an http.RoundTripper to capture Retry-After headers on 429 responses.
type retryAfterTransport struct {
	base http.RoundTripper
}

func (t *retryAfterTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err == nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		if box, ok := req.Context().Value(retryAfterKey{}).(*retryAfterBox); ok && box != nil {
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				box.set(ra)
			}
		}
	}
	return resp, err
}

// NewClient creates a new Gemini API client backed by a single reusable *genai.Client.
func NewClient(ctx context.Context, apiKey string) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("gemini API key must not be empty")
	}

	return NewClientWithConfig(ctx, &genai.ClientConfig{
		APIKey:      apiKey,
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
	})
}

// NewClientWithConfig creates a new Gemini API client from a custom genai.ClientConfig.
// It wraps the HTTP client transport to capture Retry-After headers on 429 responses.
func NewClientWithConfig(ctx context.Context, cfg *genai.ClientConfig) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("gemini client config must not be nil")
	}

	cfgCopy := *cfg
	if cfgCopy.HTTPClient == nil {
		cfgCopy.HTTPClient = &http.Client{
			Timeout:   defaultHTTPClientTimeout,
			Transport: &retryAfterTransport{base: http.DefaultTransport},
		}
	} else {
		httpCopy := *cfgCopy.HTTPClient
		base := httpCopy.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		if _, alreadyWrapped := base.(*retryAfterTransport); !alreadyWrapped {
			httpCopy.Transport = &retryAfterTransport{base: base}
		}
		cfgCopy.HTTPClient = &httpCopy
	}

	genaiClient, err := genai.NewClient(ctx, &cfgCopy)
	if err != nil {
		return nil, fmt.Errorf("failed to create Gemini client: %w", err)
	}

	return &Client{
		genaiClient:     genaiClient,
		model:           DefaultTextModel,
		imageModel:      DefaultImageModel,
		imageSize:       DefaultImageSize,
		maxRetries:      defaultImageMaxRetries,
		retryBaseDelay:  defaultRetryBaseDelay,
		detectTimeout:   defaultDetectTimeout,
		generateTimeout: defaultGenerateTimeout,
		verifyTimeout:   defaultVerifyTimeout,
		now:             time.Now,
	}, nil
}

func newClientWithConfig(ctx context.Context, cfg *genai.ClientConfig) (*Client, error) {
	return NewClientWithConfig(ctx, cfg)
}

// SetRetryConfig configures retry attempts (total tries, >= 1) and base backoff delay for image operations.
func (c *Client) SetRetryConfig(maxAttempts int, baseDelay time.Duration) {
	if maxAttempts >= 1 {
		c.maxRetries = maxAttempts
	}
	if baseDelay >= 0 {
		c.retryBaseDelay = baseDelay
	}
}

// SetImageTimeouts configures per-call timeouts for image detection, generation, and verification.
// Non-positive values leave the corresponding timeout unchanged.
func (c *Client) SetImageTimeouts(detect, generate, verify time.Duration) {
	if detect > 0 {
		c.detectTimeout = detect
	}
	if generate > 0 {
		c.generateTimeout = generate
	}
	if verify > 0 {
		c.verifyTimeout = verify
	}
}

// SetSleepFunc overrides the sleep function used during retry backoff (useful in tests).
func (c *Client) SetSleepFunc(fn func(ctx context.Context, d time.Duration) error) {
	c.sleep = fn
}

func (c *Client) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// parseRetryAfter parses a Retry-After header value (integer seconds or HTTP-date).
func parseRetryAfter(header string, now time.Time) (time.Duration, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(header); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second, true
		}
		return 0, false
	}
	if t, err := http.ParseTime(header); err == nil {
		if d := t.Sub(now); d > 0 {
			return d, true
		}
	}
	return 0, false
}

// retryableError marks an error as transient and eligible for retry.
type retryableError struct {
	err error
}

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

// nonDegradableError marks an error where degrading image size would not help (e.g. safety block).
type nonDegradableError struct {
	err error
}

func (e *nonDegradableError) Error() string { return e.err.Error() }
func (e *nonDegradableError) Unwrap() error { return e.err }

// maxTokensDegradableError marks a MAX_TOKENS response with no inline image.
// Instead of retrying the exact same request, image generation degrades immediately
// (shorter prompt and/or lower ImageSize).
type maxTokensDegradableError struct {
	err error
}

func (e *maxTokensDegradableError) Error() string { return e.err.Error() }
func (e *maxTokensDegradableError) Unwrap() error { return e.err }

func isRetryableError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	var nonDeg *nonDegradableError
	if errors.As(err, &nonDeg) {
		return false
	}
	var maxTok *maxTokensDegradableError
	if errors.As(err, &maxTok) {
		return false
	}
	var rErr *retryableError
	if errors.As(err, &rErr) {
		return true
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case http.StatusTooManyRequests,
			http.StatusInternalServerError,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func isNonDegradableError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return true
	}
	var nonDeg *nonDegradableError
	if errors.As(err, &nonDeg) {
		return true
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return true
		}
	}
	return false
}

func (c *Client) backoffDelay(attempt int, retryAfterHeader string) time.Duration {
	if ra, ok := parseRetryAfter(retryAfterHeader, c.currentTime()); ok {
		if ra > defaultMaxRetryAfter {
			return defaultMaxRetryAfter
		}
		return ra
	}
	if c.retryBaseDelay <= 0 {
		return 0
	}
	delay := c.retryBaseDelay << (attempt - 1)
	if delay > defaultMaxRetryAfter {
		delay = defaultMaxRetryAfter
	}
	// Add 0..25% jitter to avoid thundering herd.
	jitterRange := int64(delay / 4)
	if jitterRange > 0 {
		delay += time.Duration(rand.Int64N(jitterRange))
	}
	return delay
}

// callWithRetry executes fn with per-call timeout and exponential backoff on retryable errors.
func (c *Client) callWithRetry(ctx context.Context, opName string, timeout time.Duration, fn func(callCtx context.Context) error) error {
	maxAttempts := c.maxRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		box := &retryAfterBox{}
		attemptCtx := context.WithValue(ctx, retryAfterKey{}, box)
		var cancel context.CancelFunc
		if timeout > 0 {
			attemptCtx, cancel = context.WithTimeout(attemptCtx, timeout)
		}

		err := fn(attemptCtx)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return nil
		}
		lastErr = err

		if attempt >= maxAttempts || !isRetryableError(ctx, err) {
			return lastErr
		}

		delay := c.backoffDelay(attempt, box.get())
		fmt.Printf("\n    ⚠️  %s attempt %d/%d failed (%v), retrying in %v... ", opName, attempt, maxAttempts, err, delay.Round(time.Millisecond))
		if waitErr := c.wait(ctx, delay); waitErr != nil {
			return waitErr
		}
	}
	return lastErr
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
