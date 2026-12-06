package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/al03034132/devto-blog-translation-tool/internal/devto"
	"github.com/al03034132/devto-blog-translation-tool/internal/gemini"
	"github.com/al03034132/devto-blog-translation-tool/internal/images"
	"github.com/al03034132/devto-blog-translation-tool/internal/storage"
	"github.com/al03034132/devto-blog-translation-tool/internal/translator"
	"github.com/joho/godotenv"
)

func main() {
	// Load environment variables from .env file
	if err := godotenv.Load(); err != nil {
		log.Println("Warning: .env file not found, using system environment variables")
	}

	// Get API keys from environment variables
	devtoAPIKey := os.Getenv("DEVTO_API_KEY")
	geminiAPIKey := os.Getenv("GEMINI_API_KEY")
	gcsBucket := strings.TrimSpace(os.Getenv("GCS_BUCKET"))
	geminiTextModelRaw, hasTextModelEnv := os.LookupEnv("GEMINI_TEXT_MODEL")
	geminiTextModel := strings.TrimSpace(geminiTextModelRaw)
	geminiImageModelRaw, hasImageModelEnv := os.LookupEnv("GEMINI_IMAGE_MODEL")
	geminiImageModel := strings.TrimSpace(geminiImageModelRaw)
	geminiImageSize := strings.TrimSpace(os.Getenv("GEMINI_IMAGE_SIZE"))
	imageMaxChineseCharsRaw := strings.TrimSpace(os.Getenv("IMAGE_MAX_CHINESE_CHARS"))
	imageSkipDenseRaw := strings.TrimSpace(os.Getenv("IMAGE_SKIP_DENSE"))
	imageMaxCharsPerMPRaw := strings.TrimSpace(os.Getenv("IMAGE_MAX_CHARS_PER_MP"))
	imageConcurrencyRaw := strings.TrimSpace(os.Getenv("IMAGE_CONCURRENCY"))
	imageCacheRaw := strings.TrimSpace(os.Getenv("IMAGE_CACHE"))

	// Validate API keys
	if devtoAPIKey == "" {
		log.Fatal("❌ Error: DEVTO_API_KEY environment variable is not set")
	}

	if geminiAPIKey == "" {
		log.Fatal("❌ Error: GEMINI_API_KEY environment variable is not set")
	}

	// Never log the actual API keys!
	fmt.Println("✅ API keys loaded successfully")

	// Create context
	ctx := context.Background()

	// Initialize clients
	devtoClient := devto.NewClient(devtoAPIKey)
	geminiClient, err := gemini.NewClient(ctx, geminiAPIKey)
	if err != nil {
		log.Fatalf("❌ Error initializing Gemini client: %v", err)
	}
	if hasTextModelEnv && geminiTextModel == "" {
		fmt.Printf("⚠️  GEMINI_TEXT_MODEL is set to an empty value, using default %s\n", gemini.DefaultTextModel)
	}
	if geminiTextModel != "" {
		geminiClient.SetTextModel(geminiTextModel)
	}
	if warn := validateModelName("GEMINI_TEXT_MODEL", geminiClient.TextModel(), gemini.DefaultTextModel); warn != "" {
		fmt.Printf("⚠️  %s\n", warn)
	}
	if hasImageModelEnv && geminiImageModel == "" && gcsBucket != "" {
		fmt.Printf("⚠️  GEMINI_IMAGE_MODEL is set to an empty value, using default %s\n", gemini.DefaultImageModel)
	}
	if geminiImageModel != "" {
		geminiClient.SetImageModel(geminiImageModel)
	}
	if geminiImageSize != "" {
		if err := geminiClient.SetImageSize(geminiImageSize); err != nil {
			fmt.Printf("⚠️  Invalid GEMINI_IMAGE_SIZE %q (%v), using default %s\n", geminiImageSize, err, geminiClient.ImageSize())
		}
	}
	fmt.Printf("✅ Gemini text model: %s\n", geminiClient.TextModel())

	// Create translation service
	service := translator.NewService(devtoClient, geminiClient)

	// Initialize optional image translation (enabled when GCS_BUCKET is set)
	if gcsBucket != "" {
		if warn := validateModelName("GEMINI_IMAGE_MODEL", geminiClient.ImageModel(), gemini.DefaultImageModel); warn != "" {
			fmt.Printf("⚠️  %s\n", warn)
		}

		uploader, err := storage.NewGCSUploader(ctx, gcsBucket)
		if err != nil {
			log.Fatalf("❌ Error initializing GCS uploader: %v", err)
		}
		defer func() {
			if closeErr := uploader.Close(); closeErr != nil {
				log.Printf("⚠️  Error closing GCS uploader: %v", closeErr)
			}
		}()

		imgProcessor := images.NewProcessor(geminiClient, geminiClient, geminiClient, uploader)
		if imageMaxChineseCharsRaw != "" {
			maxChars, err := strconv.Atoi(imageMaxChineseCharsRaw)
			if err != nil || maxChars < 0 {
				fmt.Printf("⚠️  Invalid IMAGE_MAX_CHINESE_CHARS %q, using default %d\n", imageMaxChineseCharsRaw, imgProcessor.MaxChineseChars())
			} else {
				imgProcessor.WithMaxChineseChars(maxChars)
			}
		}
		if imageSkipDenseRaw != "" {
			skipDense, warn := parseImageSkipDense(imageSkipDenseRaw)
			if warn != "" {
				fmt.Printf("⚠️  %s\n", warn)
			}
			imgProcessor.WithSkipDense(skipDense)
		}
		if imageMaxCharsPerMPRaw != "" {
			maxPerMP, warn := parseImageMaxCharsPerMP(imageMaxCharsPerMPRaw, imgProcessor.MaxCharsPerMP())
			if warn != "" {
				fmt.Printf("⚠️  %s\n", warn)
			}
			imgProcessor.WithMaxCharsPerMP(maxPerMP)
		}
		if imageConcurrencyRaw != "" {
			concurrency, warn := parseImageConcurrency(imageConcurrencyRaw, imgProcessor.Concurrency())
			if warn != "" {
				fmt.Printf("⚠️  %s\n", warn)
			}
			imgProcessor.WithConcurrency(concurrency)
		}
		if imageCacheRaw != "" {
			cacheEnabled, warn := parseImageCache(imageCacheRaw)
			if warn != "" {
				fmt.Printf("⚠️  %s\n", warn)
			}
			imgProcessor.WithCacheEnabled(cacheEnabled)
		}
		service.SetImageProcessor(imgProcessor)
		maxCharsLabel := fmt.Sprintf("%d", imgProcessor.MaxChineseChars())
		if imgProcessor.MaxChineseChars() == 0 {
			maxCharsLabel = "unlimited"
		}
		skipDenseLabel := fmt.Sprintf("enabled (max %d chars/MP)", imgProcessor.MaxCharsPerMP())
		if !imgProcessor.SkipDense() {
			skipDenseLabel = "disabled"
		} else if imgProcessor.MaxCharsPerMP() == 0 {
			skipDenseLabel = "enabled (screenshot types only)"
		}
		cacheLabel := "enabled"
		if !imgProcessor.CacheEnabled() {
			cacheLabel = "disabled"
		}
		fmt.Printf("✅ Image translation enabled (GCS bucket: %s, model: %s, size: %s, max Chinese chars: %s, skip dense: %s, concurrency: %d, cache: %s)\n",
			gcsBucket, geminiClient.ImageModel(), geminiClient.ImageSize(), maxCharsLabel, skipDenseLabel, imgProcessor.Concurrency(), cacheLabel)
	} else {
		fmt.Println("ℹ️  GCS_BUCKET not set; Chinese image translation is disabled")
	}
	fmt.Println()

	// Display warning and get confirmation
	fmt.Println("⚠️  WARNING ⚠️")
	fmt.Println("=====================================")
	fmt.Println("This tool will:")
	fmt.Println("1. Fetch ALL your draft articles from Dev.to")
	fmt.Println("2. Translate non-English articles to English")
	if gcsBucket != "" {
		fmt.Println("3. Replace images containing Chinese text with Gemini-generated English versions uploaded to GCS")
		fmt.Println("4. UPDATE the existing draft articles with translations")
		fmt.Println("5. PUBLISH the updated articles")
	} else {
		fmt.Println("3. UPDATE the existing draft articles with translations")
		fmt.Println("4. PUBLISH the updated articles")
	}
	fmt.Println()
	fmt.Println("Note: This will UPDATE your existing drafts,")
	fmt.Println("      NOT create new articles.")
	fmt.Println("=====================================")
	fmt.Println()
	fmt.Print("Do you want to continue? (yes/no): ")

	reader := bufio.NewReader(os.Stdin)
	response, err := reader.ReadString('\n')
	if err != nil {
		log.Fatalf("❌ Error reading input: %v", err)
	}

	response = strings.TrimSpace(strings.ToLower(response))
	if response != "yes" && response != "y" {
		fmt.Println("❌ Operation cancelled by user")
		os.Exit(0)
	}

	fmt.Println()
	fmt.Println("✅ Starting translation and publishing process...")
	fmt.Println()

	// Fetch, translate, and publish draft articles
	_, err = service.TranslateDraftArticles(ctx)
	if err != nil {
		log.Fatalf("❌ Error: %v", err)
	}

	fmt.Println("🎉 Process completed!")
}

func parseImageConcurrency(raw string, defaultVal int) (int, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultVal, ""
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 1 {
		return defaultVal, fmt.Sprintf("Invalid IMAGE_CONCURRENCY %q (must be integer >= 1), using default %d", raw, defaultVal)
	}
	return n, ""
}

func parseImageCache(raw string) (bool, string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, ""
	case "0", "false", "no", "off":
		return false, ""
	default:
		return true, fmt.Sprintf("Invalid IMAGE_CACHE %q (expected 0/1 or false/true), using default enabled", raw)
	}
}

func parseImageSkipDense(raw string) (bool, string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, ""
	case "0", "false", "no", "off":
		return false, ""
	default:
		return true, fmt.Sprintf("Invalid IMAGE_SKIP_DENSE %q (expected 0/1 or false/true), using default enabled", raw)
	}
}

func parseImageMaxCharsPerMP(raw string, defaultVal int) (int, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultVal, ""
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 0 {
		return defaultVal, fmt.Sprintf("Invalid IMAGE_MAX_CHARS_PER_MP %q (must be integer >= 0), using default %d", raw, defaultVal)
	}
	return n, ""
}

func validateModelName(envName, model, defaultModel string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return fmt.Sprintf("%s is empty (default: %s); requests will fail unless a valid Gemini model is configured", envName, defaultModel)
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return fmt.Sprintf("%s %q contains whitespace (default: %s); verify the model ID is valid for Gemini v1beta API", envName, model, defaultModel)
	}
	for _, r := range trimmed {
		isValid := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '.' || r == '_' || r == '/'
		if !isValid {
			return fmt.Sprintf("%s %q contains invalid characters (default: %s); verify the model ID is valid for Gemini v1beta API", envName, model, defaultModel)
		}
	}
	if !strings.Contains(strings.ToLower(trimmed), "gemini") {
		return fmt.Sprintf("%s %q does not look like a Gemini model (default: %s); verify it is available on Gemini v1beta API", envName, model, defaultModel)
	}
	return ""
}
