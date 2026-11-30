package translator

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/al03034132/devto-blog-translation-tool/internal/devto"
	"github.com/al03034132/devto-blog-translation-tool/internal/gemini"
)

// Compile-time checks verifying concrete clients satisfy consumer-side interfaces.
var (
	_ ArticleClient  = (*devto.Client)(nil)
	_ TextTranslator = (*gemini.Client)(nil)
)

func TestFitTitleToLimit(t *testing.T) {
	longTitle := "[Notes] How to Build a Comprehensive Automated Workflow to Review and Take Over External Open Source Projects with AI Agents Every Day"
	if utf8.RuneCountInString(longTitle) <= maxTitleLen {
		t.Fatalf("test setup error: longTitle length %d must exceed %d", utf8.RuneCountInString(longTitle), maxTitleLen)
	}

	t.Run("within limit returns unchanged without calling shortener", func(t *testing.T) {
		shortTitle := "[Notes] Concise English Title"
		calls := 0
		got, status := fitTitleToLimit(context.Background(), shortTitle, maxTitleLen, func(ctx context.Context, title string, maxLen int) (string, error) {
			calls++
			return "should not be called", nil
		})
		if status != titleFitUnchanged {
			t.Errorf("status = %v, want titleFitUnchanged", status)
		}
		if got != shortTitle {
			t.Errorf("got = %q, want %q", got, shortTitle)
		}
		if calls != 0 {
			t.Errorf("calls = %d, want 0", calls)
		}
	})

	t.Run("shorten succeeds on first attempt", func(t *testing.T) {
		calls := 0
		want := "[Notes] Automating External OSS Project Reviews with AI Agents"
		got, status := fitTitleToLimit(context.Background(), longTitle, maxTitleLen, func(ctx context.Context, title string, maxLen int) (string, error) {
			calls++
			return "  " + want + "\n", nil
		})
		if status != titleFitShortened {
			t.Errorf("status = %v, want titleFitShortened", status)
		}
		if got != want {
			t.Errorf("got = %q, want %q", got, want)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1", calls)
		}
	})

	t.Run("shorten too long on first attempt succeeds on second attempt", func(t *testing.T) {
		calls := 0
		want := "[Notes] Automated AI Workflow to Review External OSS Projects"
		got, status := fitTitleToLimit(context.Background(), longTitle, maxTitleLen, func(ctx context.Context, title string, maxLen int) (string, error) {
			calls++
			if calls == 1 {
				return strings.Repeat("word ", 30), nil
			}
			return want, nil
		})
		if status != titleFitShortened {
			t.Errorf("status = %v, want titleFitShortened", status)
		}
		if got != want {
			t.Errorf("got = %q, want %q", got, want)
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2", calls)
		}
	})

	t.Run("shorten still too long after 2 attempts falls back to word boundary", func(t *testing.T) {
		calls := 0
		got, status := fitTitleToLimit(context.Background(), longTitle, maxTitleLen, func(ctx context.Context, title string, maxLen int) (string, error) {
			calls++
			return strings.Repeat("still too long ", 15), nil
		})
		if status != titleFitTruncated {
			t.Errorf("status = %v, want titleFitTruncated", status)
		}
		if calls != maxShortenTitleAttempts {
			t.Errorf("calls = %d, want %d", calls, maxShortenTitleAttempts)
		}
		want := "[Notes] How to Build a Comprehensive Automated Workflow to Review and Take Over External Open Source Projects with AI Agents"
		if got != want {
			t.Errorf("got = %q (len=%d), want %q (len=%d)", got, utf8.RuneCountInString(got), want, utf8.RuneCountInString(want))
		}
		if utf8.RuneCountInString(got) > maxTitleLen {
			t.Errorf("result length %d exceeds %d", utf8.RuneCountInString(got), maxTitleLen)
		}
	})

	t.Run("shorten error falls back to word boundary", func(t *testing.T) {
		calls := 0
		got, status := fitTitleToLimit(context.Background(), longTitle, maxTitleLen, func(ctx context.Context, title string, maxLen int) (string, error) {
			calls++
			return "", errors.New("api error")
		})
		if status != titleFitTruncated {
			t.Errorf("status = %v, want titleFitTruncated", status)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1", calls)
		}
		want := "[Notes] How to Build a Comprehensive Automated Workflow to Review and Take Over External Open Source Projects with AI Agents"
		if got != want {
			t.Errorf("got = %q, want %q", got, want)
		}
	})

	t.Run("shorten returns blank string falls back to word boundary", func(t *testing.T) {
		calls := 0
		got, status := fitTitleToLimit(context.Background(), longTitle, maxTitleLen, func(ctx context.Context, title string, maxLen int) (string, error) {
			calls++
			return "   \t\n ", nil
		})
		if status != titleFitTruncated {
			t.Errorf("status = %v, want titleFitTruncated", status)
		}
		if calls != maxShortenTitleAttempts {
			t.Errorf("calls = %d, want %d", calls, maxShortenTitleAttempts)
		}
		if utf8.RuneCountInString(got) > maxTitleLen || got == "" {
			t.Errorf("unexpected fallback result: %q", got)
		}
	})
}

type publishCall struct {
	articleID    int
	title        string
	bodyMarkdown string
	tags         []string
}

type mockArticleClient struct {
	drafts       []devto.Article
	getErr       error
	publishErrFn func(articleID int) error
	published    []publishCall
}

func (m *mockArticleClient) GetDraftArticles(ctx context.Context) ([]devto.Article, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	return m.drafts, nil
}

func (m *mockArticleClient) PublishArticle(ctx context.Context, articleID int, title, bodyMarkdown string, tags []string) error {
	if m.publishErrFn != nil {
		if err := m.publishErrFn(articleID); err != nil {
			return err
		}
	}
	m.published = append(m.published, publishCall{
		articleID:    articleID,
		title:        title,
		bodyMarkdown: bodyMarkdown,
		tags:         tags,
	})
	return nil
}

type mockTextTranslator struct {
	translateTitleFn func(ctx context.Context, title string) (string, error)
	shortenTitleFn   func(ctx context.Context, title string, maxLen int) (string, error)
	translateFn      func(ctx context.Context, text string) (string, error)

	translatedTitles []string
	shortenedTitles  []string
	translatedBodies []string
}

func (m *mockTextTranslator) TranslateTitle(ctx context.Context, title string) (string, error) {
	m.translatedTitles = append(m.translatedTitles, title)
	if m.translateTitleFn != nil {
		return m.translateTitleFn(ctx, title)
	}
	return "Translated: " + title, nil
}

func (m *mockTextTranslator) ShortenTitle(ctx context.Context, title string, maxLen int) (string, error) {
	m.shortenedTitles = append(m.shortenedTitles, title)
	if m.shortenTitleFn != nil {
		return m.shortenTitleFn(ctx, title, maxLen)
	}
	return "Shortened Title", nil
}

func (m *mockTextTranslator) Translate(ctx context.Context, text string) (string, error) {
	m.translatedBodies = append(m.translatedBodies, text)
	if m.translateFn != nil {
		return m.translateFn(ctx, text)
	}
	return "EN: " + text, nil
}

type imageProcessCall struct {
	articleID int
	markdown  string
}

type mockImageProcessor struct {
	processFn func(ctx context.Context, articleID int, markdown string) string
	calls     []imageProcessCall
}

func (m *mockImageProcessor) ProcessMarkdown(ctx context.Context, articleID int, markdown string) string {
	m.calls = append(m.calls, imageProcessCall{articleID: articleID, markdown: markdown})
	if m.processFn != nil {
		return m.processFn(ctx, articleID, markdown)
	}
	return markdown
}

func TestTranslateDraftArticles(t *testing.T) {
	t.Run("happy path strips frontmatter translates and publishes", func(t *testing.T) {
		articles := &mockArticleClient{
			drafts: []devto.Article{
				{
					ID:           101,
					Title:        "深入理解 Go 併發模式",
					BodyMarkdown: "---\ntitle: 深入理解 Go 併發模式\n---\n\n# 介紹\n\n這是內文。",
					Tags:         []string{"go", "concurrency"},
					URL:          "https://dev.to/user/go-concurrency",
				},
			},
		}
		tr := &mockTextTranslator{
			translateTitleFn: func(ctx context.Context, title string) (string, error) {
				return "  Deep Dive into Go Concurrency Patterns \n", nil
			},
			translateFn: func(ctx context.Context, text string) (string, error) {
				return "  # Intro\n\nThis is the body.  ", nil
			},
		}

		svc := NewService(articles, tr)
		got, err := svc.TranslateDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("TranslateDraftArticles returned error: %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("len(got) = %d, want 1", len(got))
		}
		if got[0].OriginalID != 101 {
			t.Errorf("OriginalID = %d, want 101", got[0].OriginalID)
		}
		if got[0].TranslatedTitle != "Deep Dive into Go Concurrency Patterns" {
			t.Errorf("TranslatedTitle = %q", got[0].TranslatedTitle)
		}
		if got[0].TranslatedBody != "# Intro\n\nThis is the body." {
			t.Errorf("TranslatedBody = %q", got[0].TranslatedBody)
		}
		if !reflect.DeepEqual(got[0].Tags, []string{"go", "concurrency"}) {
			t.Errorf("Tags = %v, want [go concurrency]", got[0].Tags)
		}
		if got[0].URL != "https://dev.to/user/go-concurrency" {
			t.Errorf("URL = %q", got[0].URL)
		}

		// Frontmatter must have been stripped before passing body to Translate.
		if len(tr.translatedBodies) != 1 || tr.translatedBodies[0] != "# 介紹\n\n這是內文。" {
			t.Errorf("body passed to Translate = %q, want frontmatter stripped", tr.translatedBodies)
		}

		if len(articles.published) != 1 {
			t.Fatalf("len(published) = %d, want 1", len(articles.published))
		}
		pub := articles.published[0]
		if pub.articleID != 101 || pub.title != "Deep Dive into Go Concurrency Patterns" || pub.bodyMarkdown != "# Intro\n\nThis is the body." {
			t.Errorf("unexpected publish call: %+v", pub)
		}
	})

	t.Run("skips English titles and translates non-English drafts", func(t *testing.T) {
		articles := &mockArticleClient{
			drafts: []devto.Article{
				{ID: 1, Title: "Already Written in English", BodyMarkdown: "Hello world"},
				{ID: 2, Title: "中文技術文章", BodyMarkdown: "內文"},
			},
		}
		tr := &mockTextTranslator{
			translateTitleFn: func(ctx context.Context, title string) (string, error) {
				return "Chinese Tech Article", nil
			},
			translateFn: func(ctx context.Context, text string) (string, error) {
				return "Body", nil
			},
		}

		svc := NewService(articles, tr)
		got, err := svc.TranslateDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("TranslateDraftArticles returned error: %v", err)
		}

		if len(got) != 1 || got[0].OriginalID != 2 {
			t.Fatalf("got = %+v, want only article ID 2", got)
		}
		if len(tr.translatedTitles) != 1 || tr.translatedTitles[0] != "中文技術文章" {
			t.Errorf("translatedTitles = %v, want only Chinese title", tr.translatedTitles)
		}
		if len(articles.published) != 1 || articles.published[0].articleID != 2 {
			t.Errorf("published = %+v, want only article ID 2", articles.published)
		}
	})

	t.Run("image processor runs on stripped markdown before body translation", func(t *testing.T) {
		articles := &mockArticleClient{
			drafts: []devto.Article{
				{
					ID:           77,
					Title:        "含圖片的文章",
					BodyMarkdown: "---\ntitle: 含圖片的文章\n---\n\n![圖](https://old.example/cn.png)\n\n說明文字",
				},
			},
		}
		imgProc := &mockImageProcessor{
			processFn: func(ctx context.Context, articleID int, markdown string) string {
				return strings.ReplaceAll(markdown, "https://old.example/cn.png", "https://gcs.example/en.png")
			},
		}
		tr := &mockTextTranslator{
			translateTitleFn: func(ctx context.Context, title string) (string, error) {
				return "Article with Images", nil
			},
			translateFn: func(ctx context.Context, text string) (string, error) {
				return "Translated: " + text, nil
			},
		}

		svc := NewService(articles, tr)
		svc.SetImageProcessor(imgProc)

		got, err := svc.TranslateDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("TranslateDraftArticles returned error: %v", err)
		}
		if len(imgProc.calls) != 1 {
			t.Fatalf("len(imgProc.calls) = %d, want 1", len(imgProc.calls))
		}
		if imgProc.calls[0].articleID != 77 {
			t.Errorf("imgProc articleID = %d, want 77", imgProc.calls[0].articleID)
		}
		if strings.Contains(imgProc.calls[0].markdown, "---") {
			t.Errorf("expected frontmatter to be removed before image processing, got %q", imgProc.calls[0].markdown)
		}
		if len(tr.translatedBodies) != 1 || !strings.Contains(tr.translatedBodies[0], "https://gcs.example/en.png") {
			t.Errorf("Translate did not receive image-processed markdown: %v", tr.translatedBodies)
		}
		if len(got) != 1 || !strings.Contains(got[0].TranslatedBody, "https://gcs.example/en.png") {
			t.Errorf("published body missing replaced image URL: %+v", got)
		}
	})

	t.Run("long translated title is shortened and fallback-truncated when needed", func(t *testing.T) {
		overLimitTitle := "[Notes] How to Build a Comprehensive Automated Workflow to Review and Take Over External Open Source Projects with AI Agents Every Day"
		articles := &mockArticleClient{
			drafts: []devto.Article{
				{ID: 10, Title: "超長標題文章一", BodyMarkdown: "內容一"},
				{ID: 11, Title: "超長標題文章二", BodyMarkdown: "內容二"},
			},
		}
		tr := &mockTextTranslator{
			translateTitleFn: func(ctx context.Context, title string) (string, error) {
				return overLimitTitle, nil
			},
			shortenTitleFn: func(ctx context.Context, title string, maxLen int) (string, error) {
				if len(articles.published) == 0 {
					return "[Notes] Automating External OSS Reviews with AI Agents", nil
				}
				return "", errors.New("shortener failed")
			},
		}

		svc := NewService(articles, tr)
		got, err := svc.TranslateDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("TranslateDraftArticles returned error: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2", len(got))
		}
		if got[0].TranslatedTitle != "[Notes] Automating External OSS Reviews with AI Agents" {
			t.Errorf("article 10 title = %q, want shortened title", got[0].TranslatedTitle)
		}
		if utf8.RuneCountInString(got[1].TranslatedTitle) > maxTitleLen {
			t.Errorf("article 11 title len = %d exceeds %d", utf8.RuneCountInString(got[1].TranslatedTitle), maxTitleLen)
		}
		if len(tr.shortenedTitles) != 2 {
			t.Errorf("ShortenTitle calls = %d, want 2", len(tr.shortenedTitles))
		}
	})

	t.Run("returns error when fetching drafts fails", func(t *testing.T) {
		articles := &mockArticleClient{getErr: errors.New("api down")}
		svc := NewService(articles, &mockTextTranslator{})

		_, err := svc.TranslateDraftArticles(context.Background())
		if err == nil || !strings.Contains(err.Error(), "failed to fetch draft articles") {
			t.Fatalf("err = %v, want fetch draft articles error", err)
		}
	})

	t.Run("returns error when no draft articles exist", func(t *testing.T) {
		articles := &mockArticleClient{drafts: nil}
		svc := NewService(articles, &mockTextTranslator{})

		_, err := svc.TranslateDraftArticles(context.Background())
		if err == nil || !strings.Contains(err.Error(), "no draft articles found") {
			t.Fatalf("err = %v, want no draft articles found error", err)
		}
	})

	t.Run("partial failures skip failed articles and continue batch", func(t *testing.T) {
		articles := &mockArticleClient{
			drafts: []devto.Article{
				{ID: 1, Title: "標題翻譯失敗", BodyMarkdown: "內容 1"},
				{ID: 2, Title: "內文翻譯失敗", BodyMarkdown: "內容 2"},
				{ID: 3, Title: "發佈失敗", BodyMarkdown: "內容 3"},
				{ID: 4, Title: "成功文章", BodyMarkdown: "內容 4"},
			},
			publishErrFn: func(articleID int) error {
				if articleID == 3 {
					return errors.New("publish rejected")
				}
				return nil
			},
		}
		tr := &mockTextTranslator{
			translateTitleFn: func(ctx context.Context, title string) (string, error) {
				if title == "標題翻譯失敗" {
					return "", errors.New("title api error")
				}
				return "EN " + title, nil
			},
			translateFn: func(ctx context.Context, text string) (string, error) {
				if text == "內容 2" {
					return "", errors.New("body api error")
				}
				return "EN " + text, nil
			},
		}

		svc := NewService(articles, tr)
		got, err := svc.TranslateDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("TranslateDraftArticles returned unexpected error: %v", err)
		}
		if len(got) != 1 || got[0].OriginalID != 4 {
			t.Fatalf("got = %+v, want only article ID 4", got)
		}
		if len(articles.published) != 1 || articles.published[0].articleID != 4 {
			t.Errorf("published = %+v, want only article ID 4", articles.published)
		}
	})
}

func TestPrintTranslations(t *testing.T) {
	svc := NewService(&mockArticleClient{}, &mockTextTranslator{})
	svc.PrintTranslations([]TranslatedArticle{
		{
			OriginalID:      1,
			OriginalTitle:   "原文標題",
			TranslatedTitle: "Translated Title",
			Tags:            []string{"go", "devto"},
			URL:             "https://dev.to/user/post",
			TranslatedBody:  "# Hello\n\nWorld",
		},
	})
}
