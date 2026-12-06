package translator

// Pipeline-order tests for issue #15 P2 item 10: the body must be translated
// first; images are processed only after that succeeds, and the (possibly
// model-altered) image URLs in the translation are replaced robustly.
//
// Reuses mockArticleClient / mockTextTranslator / mockImageProcessor from
// translator_test.go. mockImageProcessor.processFn simulates a processor that
// rewrites the original image URL to a GCS URL.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/al03034132/devto-blog-translation-tool/internal/devto"
)

const (
	origURL1 = "https://old.example/a.png"
	origURL2 = "https://old.example/b.png"
	newURL1  = "https://gcs.example/a-en.png"
	newURL2  = "https://gcs.example/b-en.png"
)

func gcsRewrite(_ context.Context, _ int, md string) string {
	md = strings.ReplaceAll(md, origURL1, newURL1)
	return strings.ReplaceAll(md, origURL2, newURL2)
}

func oneArticle(body string) *mockArticleClient {
	return &mockArticleClient{drafts: []devto.Article{{ID: 9, Title: "含圖文章", BodyMarkdown: body}}}
}

func TestOrderP2_BodyTranslationFailure_NoImageProcessing(t *testing.T) {
	articles := oneArticle("![圖](" + origURL1 + ")\n\n內文")
	tr := &mockTextTranslator{
		translateFn: func(context.Context, string) (string, error) { return "", errors.New("gemini down") },
	}
	imgProc := &mockImageProcessor{processFn: gcsRewrite}
	svc := NewService(articles, tr)
	svc.SetImageProcessor(imgProc)

	got, err := svc.TranslateDraftArticles(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 || len(articles.published) != 0 {
		t.Errorf("failed article must not be published: got=%v published=%v", got, articles.published)
	}
	if len(imgProc.calls) != 0 {
		t.Errorf("image processor must NOT run when body translation fails, calls=%d", len(imgProc.calls))
	}
}

func TestOrderP2_BodyTranslatedBeforeImageProcessing(t *testing.T) {
	articles := oneArticle("![圖](" + origURL1 + ")\n\n內文")
	var events []string
	tr := &mockTextTranslator{
		translateFn: func(_ context.Context, text string) (string, error) {
			events = append(events, "translate")
			if strings.Contains(text, "gcs.example") {
				t.Errorf("body translation must see the ORIGINAL image URL, got %q", text)
			}
			return "![fig](" + origURL1 + ")\n\nBody", nil
		},
	}
	imgProc := &mockImageProcessor{processFn: func(ctx context.Context, id int, md string) string {
		events = append(events, "images")
		return gcsRewrite(ctx, id, md)
	}}
	svc := NewService(articles, tr)
	svc.SetImageProcessor(imgProc)
	got, err := svc.TranslateDraftArticles(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("err=%v got=%d", err, len(got))
	}
	if strings.Join(events, ",") != "translate,images" {
		t.Errorf("order = %v, want translate then images", events)
	}
	if !strings.Contains(got[0].TranslatedBody, newURL1) || strings.Contains(got[0].TranslatedBody, origURL1) {
		t.Errorf("translated body should carry replaced URL: %q", got[0].TranslatedBody)
	}
	if len(articles.published) != 1 || !strings.Contains(articles.published[0].bodyMarkdown, newURL1) {
		t.Errorf("published body must carry replaced URL: %+v", articles.published)
	}
}

func TestOrderP2_MultipleImages_ReplacedInOrder(t *testing.T) {
	articles := oneArticle("![一](" + origURL1 + ")\n\n文\n\n![二](" + origURL2 + ")")
	tr := &mockTextTranslator{
		translateFn: func(context.Context, string) (string, error) {
			return "![one](" + origURL1 + ")\n\ntext\n\n![two](" + origURL2 + ")", nil
		},
	}
	svc := NewService(articles, tr)
	svc.SetImageProcessor(&mockImageProcessor{processFn: gcsRewrite})
	got, _ := svc.TranslateDraftArticles(context.Background())
	if len(got) != 1 {
		t.Fatalf("got %d", len(got))
	}
	body := got[0].TranslatedBody
	i1, i2 := strings.Index(body, newURL1), strings.Index(body, newURL2)
	if i1 < 0 || i2 < 0 || i1 > i2 {
		t.Errorf("both URLs must be replaced in order: %q", body)
	}
}

// The model may rewrite/mangle image URLs in the translation; the pipeline
// should still replace by order/count rather than exact URL string.
func TestOrderP2_ModelAlteredURL_ReplacedByPosition(t *testing.T) {
	articles := oneArticle("![圖](" + origURL1 + ")\n\n內文")
	tr := &mockTextTranslator{
		translateFn: func(context.Context, string) (string, error) {
			return "![fig](https://old.example/a.png?x=1)\n\nBody", nil // URL altered by model
		},
	}
	svc := NewService(articles, tr)
	svc.SetImageProcessor(&mockImageProcessor{processFn: gcsRewrite})
	got, _ := svc.TranslateDraftArticles(context.Background())
	if len(got) != 1 {
		t.Fatalf("got %d", len(got))
	}
	if !strings.Contains(got[0].TranslatedBody, newURL1) {
		t.Errorf("altered URL should be replaced by position: %q", got[0].TranslatedBody)
	}
}

func TestOrderP2_ImageCountMismatch_KeepsOriginalImages(t *testing.T) {
	articles := oneArticle("![一](" + origURL1 + ")\n\n![二](" + origURL2 + ")")
	tr := &mockTextTranslator{
		translateFn: func(context.Context, string) (string, error) {
			// model dropped the second image
			return "![one](" + origURL1 + ")\n\ntext", nil
		},
	}
	svc := NewService(articles, tr)
	svc.SetImageProcessor(&mockImageProcessor{processFn: gcsRewrite})
	got, err := svc.TranslateDraftArticles(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("mismatch must not fail the article: err=%v got=%d", err, len(got))
	}
	body := got[0].TranslatedBody
	if strings.Contains(body, "gcs.example") {
		t.Errorf("count mismatch -> keep original images, got %q", body)
	}
	if !strings.Contains(body, origURL1) {
		t.Errorf("original URL should be preserved: %q", body)
	}
}

func TestOrderP2_NoImageProcessor_BodyUnchanged(t *testing.T) {
	articles := oneArticle("![圖](" + origURL1 + ")")
	tr := &mockTextTranslator{
		translateFn: func(context.Context, string) (string, error) { return "![fig](" + origURL1 + ")", nil },
	}
	svc := NewService(articles, tr)
	got, _ := svc.TranslateDraftArticles(context.Background())
	if len(got) != 1 || !strings.Contains(got[0].TranslatedBody, origURL1) {
		t.Errorf("got=%+v", got)
	}
}
