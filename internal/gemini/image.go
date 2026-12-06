package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"strings"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"google.golang.org/genai"
)

const (
	// Image type categories returned by DetectChineseText.
	ImageTypeTerminalScreenshot = "terminal_screenshot"
	ImageTypeCodeScreenshot     = "code_screenshot"
	ImageTypeDiagram            = "diagram"
	ImageTypeUI                 = "ui"
	ImageTypePhoto              = "photo"
	ImageTypeOther              = "other"

	detectChinesePrompt = `Does this image contain any Chinese characters (Traditional or Simplified Chinese text)? Estimate the total number of Chinese characters visible in the image, and classify the image into one of these types: "terminal_screenshot" (terminal/CLI/tmux/console panes), "code_screenshot" (code editor/IDE/source code), "diagram" (architecture diagram, flowchart, chart, graph, infographic), "ui" (GUI/web/app screenshot), "photo" (photograph), or "other". Respond ONLY with a JSON object in the exact format {"has_chinese_text": true, "chinese_char_count": 12, "image_type": "diagram"} or {"has_chinese_text": false, "chinese_char_count": 0, "image_type": "photo"}. Do not include any other text.`

	translateImagePrompt = `Recreate this image faithfully as an English version.
Strict requirements:
1. Preserve ALL visual elements, layout, panels, dialogs, charts, diagrams, icons, arrows, colors, and non-text content identically. Do NOT omit, crop, or simplify any section.
2. Translate ALL Chinese text (Traditional or Simplified) — including small labels, legends, headers, footers, buttons, and annotations — into natural, concise English.
3. Zero Chinese characters may remain anywhere in the output image.
4. Keep code snippets, identifiers, file paths, URLs, numbers, and proper nouns/brand names as-is.
5. Slightly adjust font size or line wrapping if needed so longer English text fits cleanly without overlapping or clipping.`

	compactTranslateImagePrompt = `Translate all Chinese text in this image into concise English. Keep the exact layout, visual elements, and code unchanged. Zero Chinese characters may remain.`

	verifyImagePrompt = `The first image is the original image, and the second image is its English-translated version. Inspect both images carefully section by section (including narrow panes, small labels, headers, footers, and edges) and check four things:
1. has_chinese_text: Does the second image still contain any Chinese characters (Traditional or Simplified Chinese text)?
2. preserves_content: Does the second image preserve all major UI elements, panels, dialogs, chart/diagram sections, layout, and information from the first image (with only the text language changed to English)? Minor font sizing or spacing differences to accommodate English text are acceptable, but if any element is missing, removed, rewritten, altered in meaning, or shifted into the wrong section, set preserves_content to false.
3. has_garbled_text: Does the second image contain any garbled text, misspelled or nonsensical words, duplicated/repeated words or letters (e.g., "supplenshot", "tryou to"), overlapping/unreadable characters, or corrupted text? If uncertain, set has_garbled_text to true.
4. has_cropped_text: Is any text cut off, clipped, or cropped at the edges of the image or inside any panel, pane, or box? If uncertain, set has_cropped_text to true.
Respond ONLY with a JSON object in the exact format {"has_chinese_text": false, "preserves_content": true, "has_garbled_text": false, "has_cropped_text": false, "reason": "short string"}. Do not include any other text.`

	// defaultMaxImageDimension is the maximum pixel dimension (width or height) sent to Gemini inline.
	defaultMaxImageDimension = 2048
	// defaultMaxInlineImageBytes is the target maximum size per inline image (4 MB) so even
	// two-image verification requests stay well below Gemini's 20 MB inline payload limit.
	defaultMaxInlineImageBytes = 4 * 1024 * 1024
	// defaultStructuredJSONMaxTokens provides headroom for thinking models (e.g. gemini-4-neon)
	// when returning small structured JSON responses.
	defaultStructuredJSONMaxTokens int32 = 4096
	// smallImageDimensionThreshold is the max width/height under which requesting 2K/4K output is unnecessary.
	smallImageDimensionThreshold = 1024
	// maxDiagnosticSnippetLen limits raw model text included in error messages.
	maxDiagnosticSnippetLen = 200
)

var (
	detectChineseSchema = &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"has_chinese_text": {
				Type:        genai.TypeBoolean,
				Description: "Whether the image contains any Chinese characters.",
			},
			"chinese_char_count": {
				Type:        genai.TypeInteger,
				Description: "Estimated total number of Chinese characters visible in the image.",
			},
			"image_type": {
				Type: genai.TypeString,
				Enum: []string{
					ImageTypeTerminalScreenshot,
					ImageTypeCodeScreenshot,
					ImageTypeDiagram,
					ImageTypeUI,
					ImageTypePhoto,
					ImageTypeOther,
				},
				Description: "Category of the image (terminal_screenshot, code_screenshot, diagram, ui, photo, other).",
			},
		},
		Required: []string{"has_chinese_text", "chinese_char_count", "image_type"},
	}

	verifyImageSchema = &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"has_chinese_text": {
				Type:        genai.TypeBoolean,
				Description: "Whether the translated image still contains any Chinese characters.",
			},
			"preserves_content": {
				Type:        genai.TypeBoolean,
				Description: "Whether all major visual elements and information from the original image are preserved without omission or rewriting.",
			},
			"has_garbled_text": {
				Type:        genai.TypeBoolean,
				Description: "Whether the translated image contains garbled, misspelled, duplicated/repeated, or unreadable text.",
			},
			"has_cropped_text": {
				Type:        genai.TypeBoolean,
				Description: "Whether any text in the translated image is cropped, clipped, or cut off at image or panel edges.",
			},
			"reason": {
				Type:        genai.TypeString,
				Description: "Short explanation of the verification result or any issues found.",
			},
		},
		Required: []string{"has_chinese_text", "preserves_content", "has_garbled_text", "has_cropped_text", "reason"},
	}
)

// Detection holds the result of checking an image for Chinese text.
type Detection struct {
	HasChinese   bool
	ChineseChars int
	ImageType    string
}

// Verification holds the result of comparing an original image with its translated version.
type Verification struct {
	HasChineseText   bool
	PreservesContent bool
	HasGarbledText   bool
	HasCroppedText   bool
	Reason           string
}

// Passed reports whether the translated image passed all verification checks.
func (v Verification) Passed() bool {
	return !v.HasChineseText && v.PreservesContent && !v.HasGarbledText && !v.HasCroppedText
}

type chineseDetectionResult struct {
	HasChineseText   bool   `json:"has_chinese_text"`
	ChineseCharCount int    `json:"chinese_char_count"`
	ImageType        string `json:"image_type"`
}

type verificationResult struct {
	HasChineseText   bool   `json:"has_chinese_text"`
	PreservesContent bool   `json:"preserves_content"`
	HasGarbledText   bool   `json:"has_garbled_text"`
	HasCroppedText   bool   `json:"has_cropped_text"`
	Reason           string `json:"reason"`
}

type aspectRatioOption struct {
	label string
	ratio float64
}

var supportedAspectRatios = []aspectRatioOption{
	{label: "1:1", ratio: 1.0},
	{label: "2:3", ratio: 2.0 / 3.0},
	{label: "3:2", ratio: 3.0 / 2.0},
	{label: "3:4", ratio: 3.0 / 4.0},
	{label: "4:3", ratio: 4.0 / 3.0},
	{label: "9:16", ratio: 9.0 / 16.0},
	{label: "16:9", ratio: 16.0 / 9.0},
	{label: "21:9", ratio: 21.0 / 9.0},
}

// closestAspectRatio returns the supported Gemini aspect ratio closest to width/height
// by minimizing |log(w/h) - log(option)|. Returns "" if width or height is non-positive.
func closestAspectRatio(width, height int) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	target := math.Log(float64(width) / float64(height))
	bestLabel := supportedAspectRatios[0].label
	bestDiff := math.Inf(1)
	for _, opt := range supportedAspectRatios {
		diff := math.Abs(target - math.Log(opt.ratio))
		if diff < bestDiff {
			bestDiff = diff
			bestLabel = opt.label
		}
	}
	return bestLabel
}

// DecodeImageDimensions decodes image dimensions (supporting PNG, JPEG, and WebP)
// without decoding the full pixel data.
func DecodeImageDimensions(imageData []byte) (width, height int, ok bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(imageData))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func detectAspectRatio(imageData []byte) string {
	w, h, ok := DecodeImageDimensions(imageData)
	if !ok {
		return ""
	}
	return closestAspectRatio(w, h)
}

// preprocessImage downscales and/or compresses an image when its dimensions exceed maxDimension
// or its byte size exceeds maxBytes. If the image is already within limits or cannot be decoded
// (e.g., synthetic test fixtures), the original bytes and MIME type are returned unchanged.
func preprocessImage(imageData []byte, mimeType string, maxDimension int, maxBytes int) ([]byte, string, bool) {
	w, h, ok := DecodeImageDimensions(imageData)
	if !ok {
		return imageData, mimeType, false
	}

	needsResize := maxDimension > 0 && (w > maxDimension || h > maxDimension)
	needsCompress := maxBytes > 0 && len(imageData) > maxBytes
	if !needsResize && !needsCompress {
		return imageData, mimeType, false
	}

	src, _, err := image.Decode(bytes.NewReader(imageData))
	if err != nil {
		return imageData, mimeType, false
	}

	target := src
	if needsResize {
		newW, newH := fitDimensions(w, h, maxDimension)
		dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
		xdraw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
		target = dst
	}

	// Prefer PNG for PNG sources if the resized PNG fits within maxBytes (keeps text crisp).
	if strings.EqualFold(mimeType, "image/png") {
		var pngBuf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&pngBuf, target); err == nil {
			if maxBytes <= 0 || pngBuf.Len() <= maxBytes {
				return pngBuf.Bytes(), "image/png", true
			}
		}
	}

	// Encode as JPEG with descending quality until it fits maxBytes.
	for _, q := range []int{88, 75, 60} {
		var jpgBuf bytes.Buffer
		if err := jpeg.Encode(&jpgBuf, target, &jpeg.Options{Quality: q}); err == nil {
			if maxBytes <= 0 || jpgBuf.Len() <= maxBytes || q == 60 {
				return jpgBuf.Bytes(), "image/jpeg", true
			}
		}
	}

	return imageData, mimeType, false
}

func fitDimensions(w, h, maxDim int) (int, int) {
	if w <= maxDim && h <= maxDim {
		return w, h
	}
	if w >= h {
		newH := int(math.Round(float64(h) * float64(maxDim) / float64(w)))
		if newH < 1 {
			newH = 1
		}
		return maxDim, newH
	}
	newW := int(math.Round(float64(w) * float64(maxDim) / float64(h)))
	if newW < 1 {
		newW = 1
	}
	return newW, maxDim
}

func truncateSnippet(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " "))
	if len(s) <= maxDiagnosticSnippetLen {
		return s
	}
	return s[:maxDiagnosticSnippetLen] + "..."
}

func isBlockingFinishReason(reason genai.FinishReason) bool {
	switch reason {
	case genai.FinishReasonSafety,
		genai.FinishReasonImageSafety,
		genai.FinishReasonProhibitedContent,
		genai.FinishReasonImageProhibitedContent,
		genai.FinishReasonRecitation,
		genai.FinishReasonBlocklist,
		genai.FinishReasonSPII:
		return true
	default:
		return false
	}
}

func formatPromptFeedback(fb *genai.GenerateContentResponsePromptFeedback) string {
	if fb == nil || fb.BlockReason == "" {
		return ""
	}
	if fb.BlockReasonMessage != "" {
		return fmt.Sprintf("blockReason=%s (%s)", fb.BlockReason, truncateSnippet(fb.BlockReasonMessage))
	}
	return fmt.Sprintf("blockReason=%s", fb.BlockReason)
}

func extractJSONTextFromResponse(resp *genai.GenerateContentResponse) (string, error) {
	if resp == nil {
		return "", &retryableError{err: errors.New("nil response returned by Gemini")}
	}
	if len(resp.Candidates) == 0 {
		if fb := formatPromptFeedback(resp.PromptFeedback); fb != "" {
			return "", &nonDegradableError{err: fmt.Errorf("prompt blocked by Gemini (%s)", fb)}
		}
		return "", &retryableError{err: errors.New("no candidate returned by Gemini")}
	}
	cand := resp.Candidates[0]
	if cand == nil {
		return "", &retryableError{err: errors.New("nil candidate returned by Gemini")}
	}
	if cand.FinishReason == genai.FinishReasonMaxTokens {
		return "", &retryableError{err: errors.New("response truncated: hit MaxOutputTokens")}
	}
	if isBlockingFinishReason(cand.FinishReason) {
		return "", &nonDegradableError{err: fmt.Errorf("response blocked by Gemini (finishReason=%s)", cand.FinishReason)}
	}

	raw := strings.TrimSpace(extractTextParts(resp))
	if raw == "" {
		return "", &retryableError{err: fmt.Errorf("empty text response from Gemini (finishReason=%s)", cand.FinishReason)}
	}
	return raw, nil
}

// DetectChineseText uses the Gemini vision model to determine whether an image contains Chinese text
// and estimate how many Chinese characters appear in it.
func (c *Client) DetectChineseText(ctx context.Context, imageData []byte, mimeType string) (Detection, error) {
	client, err := c.sdkClient()
	if err != nil {
		return Detection{}, err
	}

	prepData, prepMIME, _ := preprocessImage(imageData, mimeType, defaultMaxImageDimension, defaultMaxInlineImageBytes)

	contents := []*genai.Content{
		genai.NewContentFromParts([]*genai.Part{
			genai.NewPartFromBytes(prepData, prepMIME),
			genai.NewPartFromText(detectChinesePrompt),
		}, genai.RoleUser),
	}

	var temp float32 = 0
	config := &genai.GenerateContentConfig{
		Temperature:      &temp,
		MaxOutputTokens:  defaultStructuredJSONMaxTokens,
		ResponseMIMEType: "application/json",
		ResponseSchema:   detectChineseSchema,
	}

	var detection Detection
	err = c.callWithRetry(ctx, "detect Chinese text", c.detectTimeout, func(callCtx context.Context) error {
		resp, callErr := client.Models.GenerateContent(callCtx, c.model, contents, config)
		if callErr != nil {
			return fmt.Errorf("failed to detect Chinese text: %w", callErr)
		}
		raw, respErr := extractJSONTextFromResponse(resp)
		if respErr != nil {
			return fmt.Errorf("failed to detect Chinese text: %w", respErr)
		}
		parsed, parseErr := parseChineseDetectionJSON(raw)
		if parseErr != nil {
			return &retryableError{err: fmt.Errorf("failed to parse Chinese detection JSON: %w", parseErr)}
		}
		detection = parsed
		return nil
	})
	if err != nil {
		return Detection{}, err
	}
	return detection, nil
}

func cleanJSONFence(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "```") {
		cleaned = strings.TrimPrefix(cleaned, "```json")
		cleaned = strings.TrimPrefix(cleaned, "```JSON")
		cleaned = strings.TrimPrefix(cleaned, "```")
		cleaned = strings.TrimSuffix(cleaned, "```")
		cleaned = strings.TrimSpace(cleaned)
	}
	return cleaned
}

// parseChineseDetectionJSON extracts detection fields from a JSON string.
// Returns an error if the response is empty or cannot be parsed as JSON.
func parseChineseDetectionJSON(raw string) (Detection, error) {
	cleaned := cleanJSONFence(raw)
	if cleaned == "" {
		return Detection{}, errors.New("empty detection JSON response")
	}

	var result chineseDetectionResult
	if err := json.Unmarshal([]byte(cleaned), &result); err != nil {
		return Detection{}, fmt.Errorf("invalid detection JSON (%w): %q", err, truncateSnippet(cleaned))
	}
	if result.ChineseCharCount < 0 {
		result.ChineseCharCount = 0
	}
	return Detection{
		HasChinese:   result.HasChineseText,
		ChineseChars: result.ChineseCharCount,
		ImageType:    strings.ToLower(strings.TrimSpace(result.ImageType)),
	}, nil
}

// VerifyTranslatedImage compares the original image and the generated English image
// using the configured Gemini text model to verify no Chinese text remains and all
// major visual elements and information are preserved.
func (c *Client) VerifyTranslatedImage(ctx context.Context, original []byte, originalMIME string, generated []byte, generatedMIME string) (Verification, error) {
	client, err := c.sdkClient()
	if err != nil {
		return Verification{}, err
	}

	origData, origMIME, _ := preprocessImage(original, originalMIME, defaultMaxImageDimension, defaultMaxInlineImageBytes)
	genData, genMIME, _ := preprocessImage(generated, generatedMIME, defaultMaxImageDimension, defaultMaxInlineImageBytes)

	contents := []*genai.Content{
		genai.NewContentFromParts([]*genai.Part{
			genai.NewPartFromBytes(origData, origMIME),
			genai.NewPartFromBytes(genData, genMIME),
			genai.NewPartFromText(verifyImagePrompt),
		}, genai.RoleUser),
	}

	var temp float32 = 0
	config := &genai.GenerateContentConfig{
		Temperature:      &temp,
		MaxOutputTokens:  defaultStructuredJSONMaxTokens,
		ResponseMIMEType: "application/json",
		ResponseSchema:   verifyImageSchema,
	}

	var verification Verification
	err = c.callWithRetry(ctx, "verify translated image", c.verifyTimeout, func(callCtx context.Context) error {
		resp, callErr := client.Models.GenerateContent(callCtx, c.model, contents, config)
		if callErr != nil {
			return fmt.Errorf("failed to verify translated image: %w", callErr)
		}
		raw, respErr := extractJSONTextFromResponse(resp)
		if respErr != nil {
			return fmt.Errorf("failed to verify translated image: %w", respErr)
		}
		parsed, parseErr := parseVerificationJSON(raw)
		if parseErr != nil {
			return &retryableError{err: fmt.Errorf("failed to parse verification JSON: %w", parseErr)}
		}
		verification = parsed
		return nil
	})
	if err != nil {
		return Verification{}, err
	}
	return verification, nil
}

// parseVerificationJSON extracts verification fields from a JSON string.
// Returns an error if the response is empty or cannot be parsed as JSON.
func parseVerificationJSON(raw string) (Verification, error) {
	cleaned := cleanJSONFence(raw)
	if cleaned == "" {
		return Verification{}, errors.New("empty verification JSON response")
	}

	var result verificationResult
	if err := json.Unmarshal([]byte(cleaned), &result); err != nil {
		return Verification{}, fmt.Errorf("invalid verification JSON (%w): %q", err, truncateSnippet(cleaned))
	}
	return Verification{
		HasChineseText:   result.HasChineseText,
		PreservesContent: result.PreservesContent,
		HasGarbledText:   result.HasGarbledText,
		HasCroppedText:   result.HasCroppedText,
		Reason:           strings.TrimSpace(result.Reason),
	}, nil
}

func buildTranslateImagePrompt(feedback string) string {
	feedback = strings.TrimSpace(feedback)
	if feedback == "" {
		return translateImagePrompt
	}
	return fmt.Sprintf("%s\n\nIMPORTANT CORRECTION FROM PREVIOUS ATTEMPT: The previous generated image had the following issue: %s. Fix this issue completely while keeping all other elements intact.", translateImagePrompt, feedback)
}

func buildCompactTranslateImagePrompt(feedback string) string {
	feedback = strings.TrimSpace(feedback)
	if feedback == "" {
		return compactTranslateImagePrompt
	}
	if len(feedback) > maxDiagnosticSnippetLen {
		feedback = feedback[:maxDiagnosticSnippetLen]
	}
	return fmt.Sprintf("%s Fix: %s.", compactTranslateImagePrompt, feedback)
}

// imageSizeFallbackChain returns the ordered list of ImageSize values to try,
// degrading from higher resolutions to lower resolutions and finally omitting ImageSize ("").
func imageSizeFallbackChain(configured string, imageData []byte) []string {
	start := strings.ToUpper(strings.TrimSpace(configured))
	if start == "" {
		start = DefaultImageSize
	}

	// Avoid upscaling small images unnecessarily.
	if w, h, ok := DecodeImageDimensions(imageData); ok {
		if w <= smallImageDimensionThreshold && h <= smallImageDimensionThreshold && (start == "2K" || start == "4K") {
			start = "1K"
		}
	}

	switch start {
	case "4K":
		return []string{"4K", "2K", "1K", ""}
	case "2K":
		return []string{"2K", "1K", ""}
	case "1K":
		return []string{"1K", ""}
	default:
		return []string{start, ""}
	}
}

func extractImageFromResponse(resp *genai.GenerateContentResponse) ([]byte, string, error) {
	if resp == nil {
		return nil, "", &retryableError{err: errors.New("nil response returned by Gemini")}
	}
	if len(resp.Candidates) == 0 {
		if fb := formatPromptFeedback(resp.PromptFeedback); fb != "" {
			return nil, "", &nonDegradableError{err: fmt.Errorf("image generation blocked by Gemini (%s)", fb)}
		}
		return nil, "", &retryableError{err: errors.New("no image candidate returned by Gemini")}
	}
	cand := resp.Candidates[0]
	if cand == nil {
		return nil, "", &retryableError{err: errors.New("nil image candidate returned by Gemini")}
	}

	if cand.Content == nil {
		if isBlockingFinishReason(cand.FinishReason) {
			return nil, "", &nonDegradableError{err: fmt.Errorf("image generation blocked by Gemini (finishReason=%s)", cand.FinishReason)}
		}
		if cand.FinishReason == genai.FinishReasonMaxTokens {
			return nil, "", &maxTokensDegradableError{err: fmt.Errorf("no image candidate content returned by Gemini (finishReason=%s)", cand.FinishReason)}
		}
		return nil, "", &retryableError{err: fmt.Errorf("no image candidate content returned by Gemini (finishReason=%s)", cand.FinishReason)}
	}

	for _, part := range cand.Content.Parts {
		if part == nil || part.Thought {
			continue
		}
		if part.InlineData != nil && len(part.InlineData.Data) > 0 {
			outMIME := part.InlineData.MIMEType
			if outMIME == "" {
				outMIME = "image/png"
			}
			return part.InlineData.Data, outMIME, nil
		}
	}

	textSnippet := truncateSnippet(extractTextParts(resp))
	detail := fmt.Sprintf("finishReason=%s", cand.FinishReason)
	if textSnippet != "" {
		detail = fmt.Sprintf("%s, text=%q", detail, textSnippet)
	}

	if isBlockingFinishReason(cand.FinishReason) {
		return nil, "", &nonDegradableError{err: fmt.Errorf("image generation blocked by Gemini (%s)", detail)}
	}
	if cand.FinishReason == genai.FinishReasonMaxTokens {
		return nil, "", &maxTokensDegradableError{err: fmt.Errorf("no inline image data found in Gemini response (%s)", detail)}
	}
	return nil, "", &retryableError{err: fmt.Errorf("no inline image data found in Gemini response (%s)", detail)}
}

// TranslateImage uses the configured Gemini image model to recreate an image with Chinese text translated to English.
func (c *Client) TranslateImage(ctx context.Context, imageData []byte, mimeType string) ([]byte, string, error) {
	return c.TranslateImageWithFeedback(ctx, imageData, mimeType, "")
}

// TranslateImageWithFeedback recreates an image with Chinese text translated to English,
// optionally incorporating feedback from a previous failed verification attempt.
func (c *Client) TranslateImageWithFeedback(ctx context.Context, imageData []byte, mimeType string, feedback string) ([]byte, string, error) {
	client, err := c.sdkClient()
	if err != nil {
		return nil, "", err
	}

	prepData, prepMIME, _ := preprocessImage(imageData, mimeType, defaultMaxImageDimension, defaultMaxInlineImageBytes)
	aspectRatio := detectAspectRatio(prepData)
	normalPrompt := buildTranslateImagePrompt(feedback)
	compactPrompt := buildCompactTranslateImagePrompt(feedback)

	makeContents := func(prompt string) []*genai.Content {
		return []*genai.Content{
			genai.NewContentFromParts([]*genai.Part{
				genai.NewPartFromBytes(prepData, prepMIME),
				genai.NewPartFromText(prompt),
			}, genai.RoleUser),
		}
	}

	sizes := imageSizeFallbackChain(c.ImageSize(), prepData)
	useCompactPrompt := false
	var lastErr error

	for idx := 0; idx < len(sizes); {
		imgSize := sizes[idx]
		prompt := normalPrompt
		if useCompactPrompt {
			prompt = compactPrompt
		}
		contents := makeContents(prompt)

		var imgConfig *genai.ImageConfig
		if imgSize != "" || aspectRatio != "" {
			imgConfig = &genai.ImageConfig{
				ImageSize:   imgSize,
				AspectRatio: aspectRatio,
			}
		}
		config := &genai.GenerateContentConfig{
			ResponseModalities: []string{"IMAGE", "TEXT"},
			ImageConfig:        imgConfig,
		}

		var outData []byte
		var outMIME string
		opName := "generate image"
		if imgSize != "" {
			opName = fmt.Sprintf("generate image (%s)", imgSize)
		}

		callErr := c.callWithRetry(ctx, opName, c.generateTimeout, func(callCtx context.Context) error {
			resp, genErr := client.Models.GenerateContent(callCtx, c.imageModel, contents, config)
			if genErr != nil {
				return fmt.Errorf("failed to generate translated image: %w", genErr)
			}
			data, mimeOut, extractErr := extractImageFromResponse(resp)
			if extractErr != nil {
				return extractErr
			}
			outData = data
			outMIME = mimeOut
			return nil
		})
		if callErr == nil {
			return outData, outMIME, nil
		}
		lastErr = callErr

		if isNonDegradableError(ctx, callErr) {
			break
		}

		var maxTokErr *maxTokensDegradableError
		isMaxTokens := errors.As(callErr, &maxTokErr)
		if isMaxTokens && !useCompactPrompt {
			useCompactPrompt = true
			if idx+1 < len(sizes) {
				idx++
			}
			nextSize := sizes[idx]
			if nextSize == "" {
				nextSize = "default"
			}
			curSize := imgSize
			if curSize == "" {
				curSize = "default"
			}
			fmt.Printf("\n    ⚠️  image generation at %s hit MAX_TOKENS without image, degrading to compact prompt + %s... ", curSize, nextSize)
			continue
		}

		if idx+1 >= len(sizes) {
			break
		}
		nextSize := sizes[idx+1]
		if nextSize == "" {
			nextSize = "default"
		}
		curSize := imgSize
		if curSize == "" {
			curSize = "default"
		}
		fmt.Printf("\n    ⚠️  image generation at %s failed (%v), degrading to %s... ", curSize, callErr, nextSize)
		idx++
	}

	return nil, "", lastErr
}
