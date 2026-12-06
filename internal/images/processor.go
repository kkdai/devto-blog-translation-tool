package images

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/al03034132/devto-blog-translation-tool/internal/gemini"
)

const (
	// DefaultMaxImageBytes is the maximum allowed image download size (20MB).
	DefaultMaxImageBytes int64 = 20 * 1024 * 1024
	// DefaultHTTPTimeout is the timeout for downloading an image.
	DefaultHTTPTimeout = 30 * time.Second
	// DefaultUploadTimeout is the per-call timeout for uploading a translated image.
	DefaultUploadTimeout = 60 * time.Second
	// DefaultMaxChineseChars is the maximum estimated Chinese character count
	// allowed before an image is skipped as too text-dense to redraw cleanly.
	DefaultMaxChineseChars = 250
	// DefaultMaxCharsPerMP is the default maximum Chinese character density
	// (estimated Chinese characters per megapixel) allowed when dense-image skipping is enabled.
	DefaultMaxCharsPerMP = 300
	// DefaultImageTimeBudget is the default maximum total time allowed to process
	// (generate, verify, and retry) a single image before keeping the original.
	DefaultImageTimeBudget = 5 * time.Minute
	// minCharsForDensityCheck avoids skipping small diagrams/badges with only a few Chinese characters
	// whose small pixel area would otherwise produce a misleadingly high chars/MP ratio.
	minCharsForDensityCheck = 50
	// DefaultMinImageDimension is the minimum width and height (in pixels) required
	// for an image to be processed; smaller images (icons/badges) are skipped.
	DefaultMinImageDimension = 80
	// DefaultConcurrency is the default number of images processed concurrently per article.
	DefaultConcurrency = 2
	// DefaultRateLimitInterval is the minimum interval between starting consecutive image tasks
	// to smooth out burst traffic and reduce 429 rate-limit errors.
	DefaultRateLimitInterval = 100 * time.Millisecond
	// DefaultUploadMaxRetries is the maximum total attempts for uploading a translated image.
	DefaultUploadMaxRetries = 3
	// DefaultUploadRetryBaseDelay is the initial backoff delay between upload retry attempts.
	DefaultUploadRetryBaseDelay = 500 * time.Millisecond

	downloadUserAgent = "devto-blog-translation-tool/1.0"
	downloadAccept    = "image/png,image/jpeg,image/webp,image/*;q=0.8,*/*;q=0.5"
)

var (
	errSkipGIF = errors.New("gif images are skipped")
	errSkipSVG = errors.New("svg images are skipped")
)

// ChineseDetector checks whether an image contains Chinese text.
type ChineseDetector interface {
	DetectChineseText(ctx context.Context, imageData []byte, mimeType string) (gemini.Detection, error)
}

// ImageTranslator generates an English version of an image containing Chinese text.
type ImageTranslator interface {
	TranslateImage(ctx context.Context, imageData []byte, mimeType string) ([]byte, string, error)
}

// FeedbackImageTranslator is an optional extension of ImageTranslator that accepts
// verification feedback from a previous failed attempt to guide regeneration.
type FeedbackImageTranslator interface {
	TranslateImageWithFeedback(ctx context.Context, imageData []byte, mimeType string, feedback string) ([]byte, string, error)
}

// ImageVerifier compares the original and translated images to verify quality.
type ImageVerifier interface {
	VerifyTranslatedImage(ctx context.Context, original []byte, originalMIME string, generated []byte, generatedMIME string) (gemini.Verification, error)
}

// Uploader uploads generated image bytes and returns a public URL.
type Uploader interface {
	Upload(ctx context.Context, objectName string, data []byte, contentType string) (string, error)
}

// ObjectChecker is an optional extension of Uploader that checks whether an object
// already exists in remote storage and resolves its public URL for cache reuse.
type ObjectChecker interface {
	Exists(ctx context.Context, objectName string) (bool, error)
	PublicURL(objectName string) string
}

// Stats tracks per-article image translation outcomes.
type Stats struct {
	Total            int
	Replaced         int
	SkippedCached    int
	SkippedGIF       int
	SkippedSVG       int
	SkippedTooSmall  int
	SkippedNoChinese int
	SkippedTooDense  int
	SkippedDense     int
	FailedDownload   int
	FailedDetect     int
	FailedGenerate   int
	FailedVerify     int
	FailedUpload     int
}

// SkippedTotal returns the total number of skipped images across all skip reasons.
func (s Stats) SkippedTotal() int {
	return s.SkippedCached + s.SkippedGIF + s.SkippedSVG + s.SkippedTooSmall + s.SkippedNoChinese + s.SkippedTooDense + s.SkippedDense
}

// FailedTotal returns the total number of failed images across all failure stages.
func (s Stats) FailedTotal() int {
	return s.FailedDownload + s.FailedDetect + s.FailedGenerate + s.FailedVerify + s.FailedUpload
}

// rateLimiter paces concurrent workers by enforcing a minimum interval between task dispatches.
type rateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

func (r *rateLimiter) reserve(now time.Time) time.Duration {
	if r == nil || r.interval <= 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next.IsZero() || !now.Before(r.next) {
		r.next = now.Add(r.interval)
		return 0
	}
	wait := r.next.Sub(now)
	r.next = r.next.Add(r.interval)
	return wait
}

// Processor scans markdown for images, translates those containing Chinese text, and uploads them.
type Processor struct {
	httpClient           *http.Client
	maxBytes             int64
	maxChineseChars      int
	skipDense            bool
	maxCharsPerMP        int
	imageTimeBudget      time.Duration
	minImageDimension    int
	uploadTimeout        time.Duration
	concurrency          int
	rateLimitInterval    time.Duration
	cacheEnabled         bool
	uploadMaxRetries     int
	uploadRetryBaseDelay time.Duration
	sleep                func(ctx context.Context, d time.Duration) error
	now                  func() time.Time
	detector             ChineseDetector
	translator           ImageTranslator
	verifier             ImageVerifier
	uploader             Uploader
	mu                   sync.Mutex
	logMu                sync.Mutex
	lastStats            Stats
}

// NewProcessor creates a new image Processor with default HTTP timeout, concurrency, cache, and retry settings.
func NewProcessor(detector ChineseDetector, translator ImageTranslator, verifier ImageVerifier, uploader Uploader) *Processor {
	return &Processor{
		httpClient:           &http.Client{Timeout: DefaultHTTPTimeout},
		maxBytes:             DefaultMaxImageBytes,
		maxChineseChars:      DefaultMaxChineseChars,
		skipDense:            true,
		maxCharsPerMP:        DefaultMaxCharsPerMP,
		imageTimeBudget:      DefaultImageTimeBudget,
		minImageDimension:    DefaultMinImageDimension,
		uploadTimeout:        DefaultUploadTimeout,
		concurrency:          DefaultConcurrency,
		rateLimitInterval:    DefaultRateLimitInterval,
		cacheEnabled:         true,
		uploadMaxRetries:     DefaultUploadMaxRetries,
		uploadRetryBaseDelay: DefaultUploadRetryBaseDelay,
		detector:             detector,
		translator:           translator,
		verifier:             verifier,
		uploader:             uploader,
	}
}

// WithHTTPClient overrides the HTTP client used to download images.
func (p *Processor) WithHTTPClient(client *http.Client) *Processor {
	if client != nil {
		p.httpClient = client
	}
	return p
}

// WithMaxBytes overrides the maximum allowed image download size in bytes.
func (p *Processor) WithMaxBytes(maxBytes int64) *Processor {
	if maxBytes > 0 {
		p.maxBytes = maxBytes
	}
	return p
}

// WithMaxChineseChars overrides the maximum estimated Chinese character count
// allowed before an image is skipped. Setting max to 0 disables the limit.
func (p *Processor) WithMaxChineseChars(max int) *Processor {
	if max >= 0 {
		p.maxChineseChars = max
	}
	return p
}

// MaxChineseChars returns the configured maximum Chinese character threshold (0 means unlimited).
func (p *Processor) MaxChineseChars() int {
	return p.maxChineseChars
}

// WithSkipDense enables or disables skipping dense images (terminal/code screenshots and high chars/MP).
func (p *Processor) WithSkipDense(enabled bool) *Processor {
	p.skipDense = enabled
	return p
}

// SkipDense reports whether dense/screenshot image skipping is enabled.
func (p *Processor) SkipDense() bool {
	return p.skipDense
}

// WithMaxCharsPerMP overrides the maximum Chinese characters per megapixel allowed when SkipDense is enabled.
// Setting perMP to 0 disables area-density skipping (terminal/code screenshot type skipping still applies when SkipDense is true).
func (p *Processor) WithMaxCharsPerMP(perMP int) *Processor {
	if perMP >= 0 {
		p.maxCharsPerMP = perMP
	}
	return p
}

// MaxCharsPerMP returns the configured maximum Chinese characters per megapixel (0 means disabled).
func (p *Processor) MaxCharsPerMP() int {
	return p.maxCharsPerMP
}

// WithImageTimeBudget overrides the maximum total time allowed for processing a single image
// (including generation, verification, and retries). Setting d to 0 disables the per-image time budget.
func (p *Processor) WithImageTimeBudget(d time.Duration) *Processor {
	if d >= 0 {
		p.imageTimeBudget = d
	}
	return p
}

// ImageTimeBudget returns the configured per-image processing time budget (0 means unlimited).
func (p *Processor) ImageTimeBudget() time.Duration {
	return p.imageTimeBudget
}

// WithClockFunc overrides the clock function used for per-image time budgets and elapsed logging (useful in tests).
func (p *Processor) WithClockFunc(fn func() time.Time) *Processor {
	p.now = fn
	return p
}

// WithMinImageDimension overrides the minimum width/height (in pixels) required to process an image.
// Setting minDim to 0 disables small-image skipping.
func (p *Processor) WithMinImageDimension(minDim int) *Processor {
	if minDim >= 0 {
		p.minImageDimension = minDim
	}
	return p
}

// WithUploadTimeout overrides the per-call timeout used when uploading translated images.
func (p *Processor) WithUploadTimeout(timeout time.Duration) *Processor {
	if timeout > 0 {
		p.uploadTimeout = timeout
	}
	return p
}

// WithConcurrency overrides the number of images processed concurrently per article (1 = sequential).
func (p *Processor) WithConcurrency(n int) *Processor {
	if n >= 1 {
		p.concurrency = n
	}
	return p
}

// Concurrency returns the configured number of concurrent image workers.
func (p *Processor) Concurrency() int {
	if p.concurrency < 1 {
		return DefaultConcurrency
	}
	return p.concurrency
}

// WithRateLimit overrides the minimum interval between starting consecutive image tasks.
// Setting interval to 0 disables rate limiting.
func (p *Processor) WithRateLimit(interval time.Duration) *Processor {
	if interval >= 0 {
		p.rateLimitInterval = interval
	}
	return p
}

// WithCacheEnabled enables or disables checking ObjectChecker for already-uploaded images.
func (p *Processor) WithCacheEnabled(enabled bool) *Processor {
	p.cacheEnabled = enabled
	return p
}

// CacheEnabled reports whether remote object cache reuse is enabled.
func (p *Processor) CacheEnabled() bool {
	return p.cacheEnabled
}

// WithUploadRetry overrides the maximum total upload attempts (>= 1) and initial backoff delay.
func (p *Processor) WithUploadRetry(maxAttempts int, baseDelay time.Duration) *Processor {
	if maxAttempts >= 1 {
		p.uploadMaxRetries = maxAttempts
	}
	if baseDelay >= 0 {
		p.uploadRetryBaseDelay = baseDelay
	}
	return p
}

// WithSleepFunc overrides the sleep function used for rate limiting and upload retry backoff (useful in tests).
func (p *Processor) WithSleepFunc(fn func(ctx context.Context, d time.Duration) error) *Processor {
	p.sleep = fn
	return p
}

// LastStats returns the statistics from the most recent ProcessMarkdown or ProcessTranslatedMarkdown invocation.
func (p *Processor) LastStats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastStats
}

func (p *Processor) setLastStats(stats Stats) {
	p.mu.Lock()
	p.lastStats = stats
	p.mu.Unlock()
}

func (p *Processor) logf(format string, args ...any) {
	p.logMu.Lock()
	fmt.Printf(format, args...)
	p.logMu.Unlock()
}

func (p *Processor) wait(ctx context.Context, d time.Duration) error {
	if p.sleep != nil {
		return p.sleep(ctx, d)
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

func (p *Processor) currentTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *Processor) budgetExceeded(start time.Time) bool {
	return p.imageTimeBudget > 0 && p.currentTime().Sub(start) >= p.imageTimeBudget
}

func isDenseScreenshotType(imageType string) bool {
	switch strings.ToLower(strings.TrimSpace(imageType)) {
	case gemini.ImageTypeTerminalScreenshot, gemini.ImageTypeCodeScreenshot, "terminal", "code":
		return true
	default:
		return false
	}
}

type imageOutcome int

const (
	outcomeNone imageOutcome = iota
	outcomeReplaced
	outcomeSkippedCached
	outcomeSkippedGIF
	outcomeSkippedSVG
	outcomeSkippedTooSmall
	outcomeSkippedNoChinese
	outcomeSkippedTooDense
	outcomeSkippedDense
	outcomeFailedDownload
	outcomeFailedDetect
	outcomeFailedGenerate
	outcomeFailedVerify
	outcomeFailedUpload
)

type imageResult struct {
	origURL string
	newURL  string
	outcome imageOutcome
}

// ProcessMarkdown scans markdown for images, detects Chinese text, generates English versions,
// uploads them via the configured Uploader, and replaces their URLs in the returned markdown.
// Errors on individual images are logged as warnings and leave the original URL intact.
func (p *Processor) ProcessMarkdown(ctx context.Context, articleID int, markdown string) string {
	return p.ProcessTranslatedMarkdown(ctx, articleID, markdown, markdown)
}

// ProcessTranslatedMarkdown extracts source image URLs from originalMarkdown, processes them
// (with bounded concurrency, rate limiting, and optional cache reuse), and replaces the
// corresponding image URLs in translatedMarkdown. If the image occurrence count differs between
// originalMarkdown and translatedMarkdown, it logs a warning and returns translatedMarkdown unchanged.
func (p *Processor) ProcessTranslatedMarkdown(ctx context.Context, articleID int, originalMarkdown, translatedMarkdown string) string {
	origSpans := findImageURLSpans(originalMarkdown)
	urls := ExtractImageURLs(originalMarkdown)
	stats := Stats{Total: len(urls)}
	if len(urls) == 0 {
		p.setLastStats(stats)
		return translatedMarkdown
	}

	transSpans := findImageURLSpans(translatedMarkdown)
	if len(origSpans) != len(transSpans) {
		p.logf("  ⚠️  Image count mismatch between original (%d) and translated (%d) markdown; keeping original image URLs\n", len(origSpans), len(transSpans))
		p.setLastStats(stats)
		return translatedMarkdown
	}

	results := make([]imageResult, len(urls))
	workers := p.Concurrency()
	if workers > len(urls) {
		workers = len(urls)
	}

	var limiter *rateLimiter
	if p.rateLimitInterval > 0 {
		limiter = &rateLimiter{interval: p.rateLimitInterval}
	}

	if workers <= 1 {
		for i, imgURL := range urls {
			if ctx.Err() != nil {
				break
			}
			results[i] = p.processOneImage(ctx, articleID, i, len(urls), imgURL, limiter)
		}
	} else {
		jobs := make(chan int, len(urls))
		for i := range urls {
			jobs <- i
		}
		close(jobs)

		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if ctx.Err() != nil {
						return
					}
					results[idx] = p.processOneImage(ctx, articleID, idx, len(urls), urls[idx], limiter)
				}
			}()
		}
		wg.Wait()
	}

	// Aggregate stats and build replacements deterministically in source URL order.
	replacements := make(map[string]string, len(urls))
	for _, res := range results {
		switch res.outcome {
		case outcomeReplaced:
			stats.Replaced++
			replacements[res.origURL] = res.newURL
		case outcomeSkippedCached:
			stats.SkippedCached++
			replacements[res.origURL] = res.newURL
		case outcomeSkippedGIF:
			stats.SkippedGIF++
		case outcomeSkippedSVG:
			stats.SkippedSVG++
		case outcomeSkippedTooSmall:
			stats.SkippedTooSmall++
		case outcomeSkippedNoChinese:
			stats.SkippedNoChinese++
		case outcomeSkippedTooDense:
			stats.SkippedTooDense++
		case outcomeSkippedDense:
			stats.SkippedDense++
		case outcomeFailedDownload:
			stats.FailedDownload++
		case outcomeFailedDetect:
			stats.FailedDetect++
		case outcomeFailedGenerate:
			stats.FailedGenerate++
		case outcomeFailedVerify:
			stats.FailedVerify++
		case outcomeFailedUpload:
			stats.FailedUpload++
		}
	}

	p.setLastStats(stats)
	p.logMu.Lock()
	printImageStatsSummary(stats)
	p.logMu.Unlock()

	replaced, ok := ReplaceImageURLsAligned(originalMarkdown, translatedMarkdown, replacements)
	if !ok {
		p.logf("  ⚠️  Image count mismatch between original and translated markdown; keeping original image URLs\n")
		return translatedMarkdown
	}
	return replaced
}

func (p *Processor) processOneImage(ctx context.Context, articleID, idx, total int, imgURL string, limiter *rateLimiter) imageResult {
	imgStart := p.currentTime()
	prefix := fmt.Sprintf("  🖼️  Image %d/%d: %s ... ", idx+1, total, imgURL)

	if err := ctx.Err(); err != nil {
		return imageResult{origURL: imgURL}
	}

	// Check remote object cache before rate-limiting/downloading/calling Gemini.
	if cachedURL, hit := p.checkCache(ctx, articleID, imgURL); hit {
		p.logf("%s♻️  cached (reusing %s)\n", prefix, cachedURL)
		return imageResult{
			origURL: imgURL,
			newURL:  cachedURL,
			outcome: outcomeSkippedCached,
		}
	}
	if err := ctx.Err(); err != nil {
		return imageResult{origURL: imgURL}
	}

	if waitDur := limiter.reserve(time.Now()); waitDur > 0 {
		if err := p.wait(ctx, waitDur); err != nil {
			return imageResult{origURL: imgURL}
		}
	}

	data, mimeType, err := p.downloadImage(ctx, imgURL)
	if err != nil {
		if ctx.Err() != nil {
			p.logf("%s⚠️  canceled during download, keeping original\n", prefix)
			return imageResult{origURL: imgURL, outcome: outcomeFailedDownload}
		}
		switch {
		case errors.Is(err, errSkipGIF):
			p.logf("%s⏭️  skipped (GIF)\n", prefix)
			return imageResult{origURL: imgURL, outcome: outcomeSkippedGIF}
		case errors.Is(err, errSkipSVG):
			p.logf("%s⏭️  skipped (SVG)\n", prefix)
			return imageResult{origURL: imgURL, outcome: outcomeSkippedSVG}
		default:
			p.logf("%s⚠️  download failed (%v), keeping original\n", prefix, err)
			return imageResult{origURL: imgURL, outcome: outcomeFailedDownload}
		}
	}

	w, h, hasDims := gemini.DecodeImageDimensions(data)
	meta := formatImageMeta(w, h, hasDims, len(data), mimeType)
	if hasDims && p.minImageDimension > 0 && (w < p.minImageDimension || h < p.minImageDimension) {
		p.logf("%s⏭️  skipped (too small: %s)\n", prefix, meta)
		return imageResult{origURL: imgURL, outcome: outcomeSkippedTooSmall}
	}

	imgCtx := ctx
	var budgetCancel context.CancelFunc
	if p.imageTimeBudget > 0 && p.now == nil {
		imgCtx, budgetCancel = context.WithTimeout(ctx, p.imageTimeBudget)
		defer budgetCancel()
	}

	detection, err := p.detector.DetectChineseText(imgCtx, data, mimeType)
	if err != nil {
		if p.isBudgetError(ctx, imgCtx, imgStart, err) {
			p.logf("%s⚠️  image time budget (%v) exceeded during detection [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
		} else {
			p.logf("%s⚠️  detection failed [%s] (%v), keeping original\n", prefix, meta, err)
		}
		return imageResult{origURL: imgURL, outcome: outcomeFailedDetect}
	}
	if !detection.HasChinese {
		p.logf("%s⏭️  no Chinese text [%s]\n", prefix, meta)
		return imageResult{origURL: imgURL, outcome: outcomeSkippedNoChinese}
	}
	if p.skipDense {
		if isDenseScreenshotType(detection.ImageType) {
			p.logf("%s⏭️  skipped dense screenshot (type=%s, ~%d Chinese chars) [%s], keeping original\n", prefix, detection.ImageType, detection.ChineseChars, meta)
			return imageResult{origURL: imgURL, outcome: outcomeSkippedDense}
		}
		if p.maxCharsPerMP > 0 && hasDims && w > 0 && h > 0 && detection.ChineseChars >= minCharsForDensityCheck {
			megapixels := (float64(w) * float64(h)) / 1_000_000.0
			charsPerMP := float64(detection.ChineseChars) / megapixels
			if charsPerMP > float64(p.maxCharsPerMP) {
				p.logf("%s⏭️  skipped dense image (~%d Chinese chars, %.0f chars/MP > %d) [%s], keeping original\n", prefix, detection.ChineseChars, charsPerMP, p.maxCharsPerMP, meta)
				return imageResult{origURL: imgURL, outcome: outcomeSkippedDense}
			}
		}
	}
	if p.maxChineseChars > 0 && detection.ChineseChars > p.maxChineseChars {
		p.logf("%s⏭️  too much text (~%d Chinese chars > %d) [%s], keeping original\n", prefix, detection.ChineseChars, p.maxChineseChars, meta)
		return imageResult{origURL: imgURL, outcome: outcomeSkippedTooDense}
	}

	if p.budgetExceeded(imgStart) {
		p.logf("%s⚠️  image time budget (%v) exceeded before generation [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
		return imageResult{origURL: imgURL, outcome: outcomeFailedGenerate}
	}

	translatedData, outMIME, err := p.translator.TranslateImage(imgCtx, data, mimeType)
	if err != nil {
		if p.isBudgetError(ctx, imgCtx, imgStart, err) {
			p.logf("%s⚠️  image time budget (%v) exceeded during generation [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
		} else {
			p.logf("%s⚠️  image generation failed [%s] (%v), keeping original\n", prefix, meta, err)
		}
		return imageResult{origURL: imgURL, outcome: outcomeFailedGenerate}
	}

	if p.budgetExceeded(imgStart) {
		p.logf("%s⚠️  image time budget (%v) exceeded before verification [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
		return imageResult{origURL: imgURL, outcome: outcomeFailedVerify}
	}

	verification, err := p.verifier.VerifyTranslatedImage(imgCtx, data, mimeType, translatedData, outMIME)
	if err != nil {
		if p.isBudgetError(ctx, imgCtx, imgStart, err) {
			p.logf("%s⚠️  image time budget (%v) exceeded during verification [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
		} else {
			p.logf("%s⚠️  verification failed [%s] (%v), keeping original\n", prefix, meta, err)
		}
		return imageResult{origURL: imgURL, outcome: outcomeFailedVerify}
	}

	if !verification.Passed() {
		feedback := buildVerificationFeedback(verification)
		if p.budgetExceeded(imgStart) {
			p.logf("%s⚠️  image time budget (%v) exceeded before retry (%s) [%s], keeping original\n", prefix, p.imageTimeBudget, feedback, meta)
			return imageResult{origURL: imgURL, outcome: outcomeFailedVerify}
		}
		p.logf("%s🔄 verification rejected (%s), retrying image generation once...\n", prefix, feedback)

		translatedData, outMIME, err = p.translateWithFeedback(imgCtx, data, mimeType, feedback)
		if err != nil {
			if p.isBudgetError(ctx, imgCtx, imgStart, err) {
				p.logf("%s⚠️  image time budget (%v) exceeded during retry generation [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
			} else {
				p.logf("%s⚠️  retry image generation failed [%s] (%v), keeping original\n", prefix, meta, err)
			}
			return imageResult{origURL: imgURL, outcome: outcomeFailedGenerate}
		}

		if p.budgetExceeded(imgStart) {
			p.logf("%s⚠️  image time budget (%v) exceeded before retry verification [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
			return imageResult{origURL: imgURL, outcome: outcomeFailedVerify}
		}

		verification, err = p.verifier.VerifyTranslatedImage(imgCtx, data, mimeType, translatedData, outMIME)
		if err != nil {
			if p.isBudgetError(ctx, imgCtx, imgStart, err) {
				p.logf("%s⚠️  image time budget (%v) exceeded during retry verification [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
			} else {
				p.logf("%s⚠️  retry verification failed [%s] (%v), keeping original\n", prefix, meta, err)
			}
			return imageResult{origURL: imgURL, outcome: outcomeFailedVerify}
		}
		if !verification.Passed() {
			p.logf("%s⚠️  generated image failed verification after retry (%s), keeping original\n", prefix, buildVerificationFeedback(verification))
			return imageResult{origURL: imgURL, outcome: outcomeFailedVerify}
		}
	}

	objectName := BuildObjectName(articleID, imgURL, outMIME)
	newURL, err := p.uploadWithRetry(imgCtx, prefix, objectName, translatedData, outMIME)
	if err != nil {
		if p.isBudgetError(ctx, imgCtx, imgStart, err) {
			p.logf("%s⚠️  image time budget (%v) exceeded during upload [%s], keeping original\n", prefix, p.imageTimeBudget, meta)
		} else {
			p.logf("%s⚠️  upload failed [%s] (%v), keeping original\n", prefix, meta, err)
		}
		return imageResult{origURL: imgURL, outcome: outcomeFailedUpload}
	}

	p.logf("%s✅ replaced [%s, %v]\n", prefix, meta, p.currentTime().Sub(imgStart).Round(time.Millisecond))
	return imageResult{
		origURL: imgURL,
		newURL:  newURL,
		outcome: outcomeReplaced,
	}
}

func (p *Processor) isBudgetError(parentCtx, imgCtx context.Context, start time.Time, err error) bool {
	if p.imageTimeBudget <= 0 || parentCtx.Err() != nil {
		return false
	}
	if p.budgetExceeded(start) {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) && imgCtx.Err() == context.DeadlineExceeded
}

func (p *Processor) checkCache(ctx context.Context, articleID int, imgURL string) (string, bool) {
	if !p.cacheEnabled || p.uploader == nil {
		return "", false
	}
	checker, ok := p.uploader.(ObjectChecker)
	if !ok {
		return "", false
	}

	extMIME := mimeFromURL(imgURL)
	if extMIME == "image/gif" || extMIME == "image/svg+xml" {
		return "", false
	}

	candidates := make([]string, 0, 3)
	addCandidate := func(mimeType string) {
		objName := BuildObjectName(articleID, imgURL, mimeType)
		for _, existing := range candidates {
			if existing == objName {
				return
			}
		}
		candidates = append(candidates, objName)
	}
	if extMIME == "image/png" || extMIME == "image/jpeg" || extMIME == "image/webp" {
		addCandidate(extMIME)
	}
	addCandidate("image/png")
	addCandidate("image/jpeg")
	addCandidate("image/webp")

	for _, objName := range candidates {
		if ctx.Err() != nil {
			return "", false
		}
		checkCtx := ctx
		var cancel context.CancelFunc
		if p.uploadTimeout > 0 {
			checkCtx, cancel = context.WithTimeout(ctx, p.uploadTimeout)
		}
		exists, err := checker.Exists(checkCtx, objName)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			// Cache lookup errors are non-fatal; fall through to normal processing.
			return "", false
		}
		if exists {
			return checker.PublicURL(objName), true
		}
	}
	return "", false
}

func (p *Processor) uploadWithRetry(ctx context.Context, logPrefix, objectName string, data []byte, contentType string) (string, error) {
	maxAttempts := p.uploadMaxRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		uploadCtx := ctx
		var cancel context.CancelFunc
		if p.uploadTimeout > 0 {
			uploadCtx, cancel = context.WithTimeout(ctx, p.uploadTimeout)
		}
		newURL, err := p.uploader.Upload(uploadCtx, objectName, data, contentType)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return newURL, nil
		}
		lastErr = err
		if attempt >= maxAttempts || ctx.Err() != nil {
			break
		}
		delay := p.uploadRetryBaseDelay << (attempt - 1)
		p.logf("%s🔄 upload attempt %d/%d failed (%v), retrying in %v...\n", logPrefix, attempt, maxAttempts, err, delay.Round(time.Millisecond))
		if waitErr := p.wait(ctx, delay); waitErr != nil {
			return "", waitErr
		}
	}
	return "", lastErr
}

func (p *Processor) translateWithFeedback(ctx context.Context, imageData []byte, mimeType, feedback string) ([]byte, string, error) {
	if ft, ok := p.translator.(FeedbackImageTranslator); ok {
		return ft.TranslateImageWithFeedback(ctx, imageData, mimeType, feedback)
	}
	return p.translator.TranslateImage(ctx, imageData, mimeType)
}

func buildVerificationFeedback(v gemini.Verification) string {
	var parts []string
	if v.HasChineseText {
		parts = append(parts, "still contains untranslated Chinese characters")
	}
	if !v.PreservesContent {
		parts = append(parts, "missing, altered, or rewritten content/visual elements")
	}
	if v.HasGarbledText {
		parts = append(parts, "contains garbled, misspelled, or repeated text")
	}
	if v.HasCroppedText {
		parts = append(parts, "contains cropped or clipped text")
	}
	if reason := strings.TrimSpace(v.Reason); reason != "" {
		parts = append(parts, reason)
	}
	if len(parts) == 0 {
		return "quality check failed"
	}
	return strings.Join(parts, "; ")
}

func formatImageMeta(w, h int, hasDims bool, byteLen int, mimeType string) string {
	kb := float64(byteLen) / 1024.0
	if hasDims {
		return fmt.Sprintf("%dx%d, %.1fKB, %s", w, h, kb, mimeType)
	}
	return fmt.Sprintf("%.1fKB, %s", kb, mimeType)
}

func printImageStatsSummary(s Stats) {
	fmt.Printf("  📊 Images summary: total=%d, replaced=%d, skipped=%d (cached=%d, no-chinese=%d, dense=%d, too-dense=%d, small=%d, gif=%d, svg=%d), failed=%d (download=%d, detect=%d, generate=%d, verify=%d, upload=%d)\n",
		s.Total, s.Replaced,
		s.SkippedTotal(), s.SkippedCached, s.SkippedNoChinese, s.SkippedDense, s.SkippedTooDense, s.SkippedTooSmall, s.SkippedGIF, s.SkippedSVG,
		s.FailedTotal(), s.FailedDownload, s.FailedDetect, s.FailedGenerate, s.FailedVerify, s.FailedUpload,
	)
}

func isGenericContentType(mediaType string) bool {
	return mediaType == "" || mediaType == "application/octet-stream" || mediaType == "binary/octet-stream"
}

func isSVGData(data []byte) bool {
	prefix := data
	if len(prefix) > 512 {
		prefix = prefix[:512]
	}
	trimmed := strings.ToLower(strings.TrimSpace(string(bytes.TrimPrefix(prefix, []byte{0xEF, 0xBB, 0xBF}))))
	return strings.HasPrefix(trimmed, "<svg") ||
		(strings.HasPrefix(trimmed, "<?xml") && strings.Contains(trimmed, "<svg"))
}

func mimeFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".svg":
		return "image/svg+xml"
	default:
		return ""
	}
}

func (p *Processor) downloadImage(ctx context.Context, imgURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imgURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("invalid image URL: %w", err)
	}
	req.Header.Set("User-Agent", downloadUserAgent)
	req.Header.Set("Accept", downloadAccept)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	rawCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
	var mediaType string
	if rawCT != "" {
		if parsed, _, parseErr := mime.ParseMediaType(rawCT); parseErr == nil {
			mediaType = strings.ToLower(parsed)
		}
	}

	// Fast-path skip/reject when Content-Type is explicit and non-generic.
	if !isGenericContentType(mediaType) {
		switch mediaType {
		case "image/gif":
			return nil, "", errSkipGIF
		case "image/svg+xml":
			return nil, "", errSkipSVG
		case "image/jpg":
			mediaType = "image/jpeg"
		}
		if !strings.HasPrefix(mediaType, "image/") {
			return nil, "", fmt.Errorf("non-image Content-Type %q", mediaType)
		}
		if mediaType != "image/png" && mediaType != "image/jpeg" && mediaType != "image/webp" {
			return nil, "", fmt.Errorf("unsupported image type %q", mediaType)
		}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, p.maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > p.maxBytes {
		return nil, "", fmt.Errorf("image exceeds %d bytes limit", p.maxBytes)
	}
	if len(data) == 0 {
		return nil, "", errors.New("empty image response")
	}

	// Fallback MIME detection from magic bytes (and URL extension) when header was missing/generic.
	if isGenericContentType(mediaType) {
		detected := strings.ToLower(http.DetectContentType(data))
		if strings.HasPrefix(detected, "image/") {
			mediaType = detected
		} else if isSVGData(data) {
			mediaType = "image/svg+xml"
		} else if extMIME := mimeFromURL(imgURL); extMIME != "" {
			mediaType = extMIME
		} else {
			return nil, "", fmt.Errorf("non-image content (header %q, detected %q)", rawCT, detected)
		}

		if mediaType == "image/jpg" {
			mediaType = "image/jpeg"
		}
		if mediaType == "image/gif" {
			return nil, "", errSkipGIF
		}
		if mediaType == "image/svg+xml" {
			return nil, "", errSkipSVG
		}
		if mediaType != "image/png" && mediaType != "image/jpeg" && mediaType != "image/webp" {
			return nil, "", fmt.Errorf("unsupported image type %q", mediaType)
		}
	}

	return data, mediaType, nil
}

// BuildObjectName builds the GCS object path:
// devto-images/<articleID>/<first 16 hex chars of sha256(originalURL)>-en.<ext>
func BuildObjectName(articleID int, originalURL, mimeType string) string {
	sum := sha256.Sum256([]byte(originalURL))
	hash16 := hex.EncodeToString(sum[:])[:16]
	ext := extensionForMIME(mimeType)
	return fmt.Sprintf("devto-images/%d/%s-en.%s", articleID, hash16, ext)
}

func extensionForMIME(mimeType string) string {
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err == nil {
		mimeType = mediaType
	}
	switch strings.ToLower(mimeType) {
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/webp":
		return "webp"
	case "image/png":
		return "png"
	default:
		return "png"
	}
}
