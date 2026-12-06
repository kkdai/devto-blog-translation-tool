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
	DefaultMaxChineseChars = 120
	// DefaultMinImageDimension is the minimum width and height (in pixels) required
	// for an image to be processed; smaller images (icons/badges) are skipped.
	DefaultMinImageDimension = 80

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

// Stats tracks per-article image translation outcomes.
type Stats struct {
	Total            int
	Replaced         int
	SkippedGIF       int
	SkippedSVG       int
	SkippedTooSmall  int
	SkippedNoChinese int
	SkippedTooDense  int
	FailedDownload   int
	FailedDetect     int
	FailedGenerate   int
	FailedVerify     int
	FailedUpload     int
}

// SkippedTotal returns the total number of skipped images across all skip reasons.
func (s Stats) SkippedTotal() int {
	return s.SkippedGIF + s.SkippedSVG + s.SkippedTooSmall + s.SkippedNoChinese + s.SkippedTooDense
}

// FailedTotal returns the total number of failed images across all failure stages.
func (s Stats) FailedTotal() int {
	return s.FailedDownload + s.FailedDetect + s.FailedGenerate + s.FailedVerify + s.FailedUpload
}

// Processor scans markdown for images, translates those containing Chinese text, and uploads them.
type Processor struct {
	httpClient        *http.Client
	maxBytes          int64
	maxChineseChars   int
	minImageDimension int
	uploadTimeout     time.Duration
	detector          ChineseDetector
	translator        ImageTranslator
	verifier          ImageVerifier
	uploader          Uploader
	lastStats         Stats
}

// NewProcessor creates a new image Processor with default HTTP timeout and size limit.
func NewProcessor(detector ChineseDetector, translator ImageTranslator, verifier ImageVerifier, uploader Uploader) *Processor {
	return &Processor{
		httpClient:        &http.Client{Timeout: DefaultHTTPTimeout},
		maxBytes:          DefaultMaxImageBytes,
		maxChineseChars:   DefaultMaxChineseChars,
		minImageDimension: DefaultMinImageDimension,
		uploadTimeout:     DefaultUploadTimeout,
		detector:          detector,
		translator:        translator,
		verifier:          verifier,
		uploader:          uploader,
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

// LastStats returns the statistics from the most recent ProcessMarkdown invocation.
func (p *Processor) LastStats() Stats {
	return p.lastStats
}

// ProcessMarkdown scans markdown for images, detects Chinese text, generates English versions,
// uploads them via the configured Uploader, and replaces their URLs in the returned markdown.
// Errors on individual images are logged as warnings and leave the original URL intact.
func (p *Processor) ProcessMarkdown(ctx context.Context, articleID int, markdown string) string {
	urls := ExtractImageURLs(markdown)
	stats := Stats{Total: len(urls)}
	if len(urls) == 0 {
		p.lastStats = stats
		return markdown
	}

	replacements := make(map[string]string)

	for i, imgURL := range urls {
		imgStart := time.Now()
		fmt.Printf("  🖼️  Image %d/%d: %s ... ", i+1, len(urls), imgURL)

		data, mimeType, err := p.downloadImage(ctx, imgURL)
		if err != nil {
			switch {
			case errors.Is(err, errSkipGIF):
				stats.SkippedGIF++
				fmt.Println("⏭️  skipped (GIF)")
			case errors.Is(err, errSkipSVG):
				stats.SkippedSVG++
				fmt.Println("⏭️  skipped (SVG)")
			default:
				stats.FailedDownload++
				fmt.Printf("⚠️  download failed (%v), keeping original\n", err)
			}
			continue
		}

		w, h, hasDims := gemini.DecodeImageDimensions(data)
		meta := formatImageMeta(w, h, hasDims, len(data), mimeType)
		if hasDims && p.minImageDimension > 0 && (w < p.minImageDimension || h < p.minImageDimension) {
			stats.SkippedTooSmall++
			fmt.Printf("⏭️  skipped (too small: %s)\n", meta)
			continue
		}

		detection, err := p.detector.DetectChineseText(ctx, data, mimeType)
		if err != nil {
			stats.FailedDetect++
			fmt.Printf("⚠️  detection failed [%s] (%v), keeping original\n", meta, err)
			continue
		}
		if !detection.HasChinese {
			stats.SkippedNoChinese++
			fmt.Printf("⏭️  no Chinese text [%s]\n", meta)
			continue
		}
		if p.maxChineseChars > 0 && detection.ChineseChars > p.maxChineseChars {
			stats.SkippedTooDense++
			fmt.Printf("⏭️  too much text (~%d Chinese chars > %d) [%s], keeping original\n", detection.ChineseChars, p.maxChineseChars, meta)
			continue
		}

		translatedData, outMIME, err := p.translator.TranslateImage(ctx, data, mimeType)
		if err != nil {
			stats.FailedGenerate++
			fmt.Printf("⚠️  image generation failed [%s] (%v), keeping original\n", meta, err)
			continue
		}

		verification, err := p.verifier.VerifyTranslatedImage(ctx, data, mimeType, translatedData, outMIME)
		if err != nil {
			stats.FailedVerify++
			fmt.Printf("⚠️  verification failed [%s] (%v), keeping original\n", meta, err)
			continue
		}

		if verification.HasChineseText || !verification.PreservesContent {
			feedback := buildVerificationFeedback(verification)
			fmt.Printf("\n    🔄 verification rejected (%s), retrying image generation once... ", feedback)

			translatedData, outMIME, err = p.translateWithFeedback(ctx, data, mimeType, feedback)
			if err != nil {
				stats.FailedGenerate++
				fmt.Printf("⚠️  retry image generation failed [%s] (%v), keeping original\n", meta, err)
				continue
			}

			verification, err = p.verifier.VerifyTranslatedImage(ctx, data, mimeType, translatedData, outMIME)
			if err != nil {
				stats.FailedVerify++
				fmt.Printf("⚠️  retry verification failed [%s] (%v), keeping original\n", meta, err)
				continue
			}
			if verification.HasChineseText {
				stats.FailedVerify++
				fmt.Printf("⚠️  generated image still contains Chinese text after retry (%s), keeping original\n", verification.Reason)
				continue
			}
			if !verification.PreservesContent {
				stats.FailedVerify++
				reason := verification.Reason
				if reason == "" {
					reason = "missing elements"
				}
				fmt.Printf("⚠️  generated image lost content after retry (%s), keeping original\n", reason)
				continue
			}
		}

		objectName := BuildObjectName(articleID, imgURL, outMIME)
		uploadCtx := ctx
		var cancelUpload context.CancelFunc
		if p.uploadTimeout > 0 {
			uploadCtx, cancelUpload = context.WithTimeout(ctx, p.uploadTimeout)
		}
		newURL, err := p.uploader.Upload(uploadCtx, objectName, translatedData, outMIME)
		if cancelUpload != nil {
			cancelUpload()
		}
		if err != nil {
			stats.FailedUpload++
			fmt.Printf("⚠️  upload failed [%s] (%v), keeping original\n", meta, err)
			continue
		}

		replacements[imgURL] = newURL
		stats.Replaced++
		fmt.Printf("✅ replaced [%s, %v]\n", meta, time.Since(imgStart).Round(time.Millisecond))
	}

	p.lastStats = stats
	printImageStatsSummary(stats)
	return ReplaceImageURLs(markdown, replacements)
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
		parts = append(parts, "missing or altered visual elements")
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
	fmt.Printf("  📊 Images summary: total=%d, replaced=%d, skipped=%d (no-chinese=%d, too-dense=%d, small=%d, gif=%d, svg=%d), failed=%d (download=%d, detect=%d, generate=%d, verify=%d, upload=%d)\n",
		s.Total, s.Replaced,
		s.SkippedTotal(), s.SkippedNoChinese, s.SkippedTooDense, s.SkippedTooSmall, s.SkippedGIF, s.SkippedSVG,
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
