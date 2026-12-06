package translator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/al03034132/devto-blog-translation-tool/internal/devto"
	"github.com/al03034132/devto-blog-translation-tool/internal/images"
	"github.com/al03034132/devto-blog-translation-tool/internal/utils"
)

const (
	// Dev.to API enforces a 128-character limit on article titles.
	maxTitleLen             = 128
	maxShortenTitleAttempts = 2
)

type titleFitStatus int

const (
	titleFitUnchanged titleFitStatus = iota
	titleFitShortened
	titleFitTruncated
)

type titleShortenFunc func(ctx context.Context, title string, maxLen int) (string, error)

// fitTitleToLimit ensures title fits within maxTitleLen runes.
// If title exceeds maxTitleLen, it calls shorten up to maxShortenTitleAttempts times.
// If shortening fails or still exceeds maxTitleLen, it falls back to word-boundary truncation.
func fitTitleToLimit(ctx context.Context, title string, shorten titleShortenFunc) (string, titleFitStatus) {
	if utf8.RuneCountInString(title) <= maxTitleLen {
		return title, titleFitUnchanged
	}

	if shorten != nil {
		for attempt := 0; attempt < maxShortenTitleAttempts; attempt++ {
			shortened, err := shorten(ctx, title, maxTitleLen)
			if err != nil {
				break
			}
			shortened = strings.TrimSpace(shortened)
			if shortened != "" && utf8.RuneCountInString(shortened) <= maxTitleLen {
				return shortened, titleFitShortened
			}
		}
	}

	return utils.TruncateAtWordBoundary(title, maxTitleLen), titleFitTruncated
}

// ArticleClient fetches draft articles and publishes translated updates.
type ArticleClient interface {
	GetDraftArticles(ctx context.Context) ([]devto.Article, error)
	PublishArticle(ctx context.Context, articleID int, title, bodyMarkdown string, tags []string) error
}

// TextTranslator translates article titles and markdown content to English.
type TextTranslator interface {
	TranslateTitle(ctx context.Context, title string) (string, error)
	ShortenTitle(ctx context.Context, title string, maxLen int) (string, error)
	Translate(ctx context.Context, text string) (string, error)
}

// ImageProcessor detects and replaces images containing Chinese text in markdown.
type ImageProcessor interface {
	ProcessMarkdown(ctx context.Context, articleID int, markdown string) string
}

// TranslatedImageProcessor is an optional extension of ImageProcessor that extracts
// source image URLs from the original markdown and applies replacements to the
// translated markdown, guarding against URL alterations or count mismatches.
type TranslatedImageProcessor interface {
	ProcessTranslatedMarkdown(ctx context.Context, articleID int, originalMarkdown, translatedMarkdown string) string
}

// Service handles the translation of Dev.to articles
type Service struct {
	devtoClient    ArticleClient
	geminiClient   TextTranslator
	imageProcessor ImageProcessor
}

// TranslatedArticle represents an article with its translation
type TranslatedArticle struct {
	OriginalID      int
	OriginalTitle   string
	TranslatedTitle string
	OriginalBody    string
	TranslatedBody  string
	Tags            []string
	URL             string
}

// NewService creates a new translation service
func NewService(devtoClient ArticleClient, geminiClient TextTranslator) *Service {
	return &Service{
		devtoClient:  devtoClient,
		geminiClient: geminiClient,
	}
}

// SetImageProcessor configures an optional image processor for translating Chinese text in images.
func (s *Service) SetImageProcessor(p ImageProcessor) {
	s.imageProcessor = p
}

func (s *Service) applyImageProcessing(ctx context.Context, articleID int, originalMarkdown, translatedMarkdown string) string {
	if s.imageProcessor == nil {
		return translatedMarkdown
	}
	if tp, ok := s.imageProcessor.(TranslatedImageProcessor); ok {
		return tp.ProcessTranslatedMarkdown(ctx, articleID, originalMarkdown, translatedMarkdown)
	}

	origURLs := images.ExtractImageURLOccurrences(originalMarkdown)
	if len(origURLs) == 0 {
		return translatedMarkdown
	}
	transURLs := images.ExtractImageURLOccurrences(translatedMarkdown)
	if len(origURLs) != len(transURLs) {
		fmt.Printf("  ⚠️  Image count mismatch between original (%d) and translated (%d) markdown; keeping original image URLs\n", len(origURLs), len(transURLs))
		return translatedMarkdown
	}

	processedOrig := s.imageProcessor.ProcessMarkdown(ctx, articleID, originalMarkdown)
	procURLs := images.ExtractImageURLOccurrences(processedOrig)
	if len(procURLs) != len(origURLs) {
		fmt.Printf("  ⚠️  Image count mismatch after image processing (%d vs %d); keeping original image URLs\n", len(procURLs), len(origURLs))
		return translatedMarkdown
	}

	replacements := make(map[string]string)
	for i, origURL := range origURLs {
		if procURLs[i] != origURL {
			replacements[origURL] = procURLs[i]
		}
	}
	replaced, ok := images.ReplaceImageURLsAligned(originalMarkdown, translatedMarkdown, replacements)
	if !ok {
		return translatedMarkdown
	}
	return replaced
}

// TranslateDraftArticles fetches draft articles, translates them, and publishes them
func (s *Service) TranslateDraftArticles(ctx context.Context) ([]TranslatedArticle, error) {
	// Fetch draft articles from Dev.to
	fmt.Println("🔍 Fetching draft articles from Dev.to...")
	articles, err := s.devtoClient.GetDraftArticles(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch draft articles: %w", err)
	}

	if len(articles) == 0 {
		return nil, errors.New("no draft articles found")
	}

	fmt.Printf("\n✅ Found %d draft article(s)\n\n", len(articles))

	var translatedArticles []TranslatedArticle
	skippedCount := 0
	successCount := 0
	failedCount := 0

	for i, article := range articles {
		fmt.Printf("[%d/%d] Article ID: %d\n", i+1, len(articles), article.ID)
		fmt.Printf("  Original Title: %s\n", article.Title)

		// Check if title is already in English
		if utils.IsEnglish(article.Title) {
			fmt.Println("  ⏭️  Skipping: Title is already in English")
			skippedCount++
			fmt.Println()
			continue
		}

		// Translate title
		fmt.Print("  Translating title... ")
		translatedTitle, err := s.geminiClient.TranslateTitle(ctx, article.Title)
		if err != nil {
			fmt.Printf("❌ Failed: %v\n", err)
			failedCount++
			fmt.Println()
			continue
		}
		translatedTitle = strings.TrimSpace(translatedTitle)
		var fitStatus titleFitStatus
		translatedTitle, fitStatus = fitTitleToLimit(ctx, translatedTitle, s.geminiClient.ShortenTitle)
		fmt.Printf("✅\n")
		fmt.Printf("  Translated Title: %s\n", translatedTitle)
		switch fitStatus {
		case titleFitShortened:
			fmt.Printf("  ✂️  Title shortened to %d characters (Dev.to limit)\n", utf8.RuneCountInString(translatedTitle))
		case titleFitTruncated:
			fmt.Printf("  ⚠️  Title truncated at word boundary to %d characters (Dev.to limit)\n", utf8.RuneCountInString(translatedTitle))
		}

		// Remove frontmatter before translation
		contentToTranslate := utils.RemoveFrontmatter(article.BodyMarkdown)

		// Translate body first so failed translations do not incur image generation costs
		// and long GCS URLs are not altered by the text translation model.
		fmt.Print("  Translating content... ")
		if utils.HasFrontmatter(article.BodyMarkdown) {
			fmt.Print("(removing frontmatter) ")
		}
		translatedBody, err := s.geminiClient.Translate(ctx, contentToTranslate)
		if err != nil {
			fmt.Printf("❌ Failed: %v\n", err)
			failedCount++
			fmt.Println()
			continue
		}
		translatedBody = strings.TrimSpace(translatedBody)
		fmt.Println("✅")

		// Replace images containing Chinese text with English versions (when enabled)
		translatedBody = s.applyImageProcessing(ctx, article.ID, contentToTranslate, translatedBody)

		// Update and publish the article to Dev.to
		fmt.Printf("  Updating article ID %d and publishing... ", article.ID)
		err = s.devtoClient.PublishArticle(ctx, article.ID, translatedTitle, translatedBody, article.Tags)
		if err != nil {
			fmt.Printf("❌ Failed: %v\n", err)
			failedCount++
			fmt.Println()
			continue
		}
		fmt.Println("✅ Published!")

		translatedArticles = append(translatedArticles, TranslatedArticle{
			OriginalID:      article.ID,
			OriginalTitle:   article.Title,
			TranslatedTitle: translatedTitle,
			OriginalBody:    article.BodyMarkdown,
			TranslatedBody:  translatedBody,
			Tags:            article.Tags,
			URL:             article.URL,
		})

		successCount++
		fmt.Println()
	}

	// Print summary
	fmt.Println("========================================")
	fmt.Println("SUMMARY")
	fmt.Println("========================================")
	fmt.Printf("✅ Translated & Published: %d\n", successCount)
	fmt.Printf("⏭️  Skipped (English): %d\n", skippedCount)
	fmt.Printf("❌ Failed: %d\n", failedCount)
	fmt.Printf("📊 Total processed: %d\n", len(articles))
	fmt.Println("========================================")
	fmt.Println()

	return translatedArticles, nil
}

// PrintTranslations prints the translated articles
func (s *Service) PrintTranslations(articles []TranslatedArticle) {
	fmt.Println("========================================")
	fmt.Println("TRANSLATION RESULTS")
	fmt.Println("========================================")
	fmt.Println()

	for i, article := range articles {
		fmt.Printf("Article #%d (ID: %d)\n", i+1, article.OriginalID)
		fmt.Println(strings.Repeat("-", 80))
		fmt.Printf("Original Title: %s\n", article.OriginalTitle)
		fmt.Printf("Translated Title: %s\n", article.TranslatedTitle)
		fmt.Println()
		fmt.Printf("Tags: %s\n", strings.Join(article.Tags, ", "))
		fmt.Printf("URL: %s\n", article.URL)
		fmt.Println()
		fmt.Println("Translated Content:")
		fmt.Println(strings.Repeat("-", 80))
		fmt.Println(article.TranslatedBody)
		fmt.Println()
		fmt.Println(strings.Repeat("=", 80))
		fmt.Println()
	}
}
