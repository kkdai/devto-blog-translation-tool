package devto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(t *testing.T, srv *httptest.Server, sleeps *[]time.Duration) *Client {
	t.Helper()
	c := NewClient("test-api-key", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	c.pageDelay = 0
	c.sleep = func(ctx context.Context, d time.Duration) error {
		if sleeps != nil {
			*sleeps = append(*sleeps, d)
		}
		return ctx.Err()
	}
	return c
}

func TestNewClientOptions(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		c := NewClient("my-key")
		if c.apiKey != "my-key" {
			t.Errorf("apiKey = %q, want %q", c.apiKey, "my-key")
		}
		if c.baseURL != defaultBaseURL {
			t.Errorf("baseURL = %q, want %q", c.baseURL, defaultBaseURL)
		}
		if c.httpClient == nil {
			t.Fatal("httpClient is nil")
		}
		if c.httpClient.Timeout != defaultTimeout {
			t.Errorf("httpClient.Timeout = %v, want %v", c.httpClient.Timeout, defaultTimeout)
		}
	})

	t.Run("custom options and nil/blank handling", func(t *testing.T) {
		customHTTP := &http.Client{Timeout: 5 * time.Second}
		c := NewClient(
			"my-key",
			nil,
			WithBaseURL("https://example.test/api///"),
			WithBaseURL("   "),
			WithHTTPClient(customHTTP),
			WithHTTPClient(nil),
		)
		if c.baseURL != "https://example.test/api" {
			t.Errorf("baseURL = %q, want %q", c.baseURL, "https://example.test/api")
		}
		if c.httpClient != customHTTP {
			t.Errorf("httpClient was not set to custom client")
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		header string
		want   time.Duration
		ok     bool
	}{
		{name: "empty", header: "", want: 0, ok: false},
		{name: "whitespace", header: "   ", want: 0, ok: false},
		{name: "positive seconds", header: "5", want: 5 * time.Second, ok: true},
		{name: "trimmed seconds", header: " 12 ", want: 12 * time.Second, ok: true},
		{name: "zero seconds", header: "0", want: 0, ok: false},
		{name: "negative seconds", header: "-4", want: 0, ok: false},
		{
			name:   "future http date",
			header: now.Add(15 * time.Second).Format(http.TimeFormat),
			want:   15 * time.Second,
			ok:     true,
		},
		{
			name:   "past http date",
			header: now.Add(-10 * time.Second).Format(http.TimeFormat),
			want:   0,
			ok:     false,
		},
		{name: "invalid value", header: "not-a-date", want: 0, ok: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tc.header, now)
			if ok != tc.ok || got != tc.want {
				t.Errorf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.header, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestGetDraftArticlesPagination(t *testing.T) {
	t.Run("multiple pages until partial page", func(t *testing.T) {
		var requestedPages []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("method = %s, want GET", r.Method)
			}
			if r.URL.Path != "/articles/me/unpublished" {
				t.Errorf("path = %s, want /articles/me/unpublished", r.URL.Path)
			}
			if got := r.Header.Get("api-key"); got != "test-api-key" {
				t.Errorf("api-key header = %q, want %q", got, "test-api-key")
			}
			if got := r.Header.Get("Accept"); got != "application/vnd.forem.api-v1+json" {
				t.Errorf("Accept header = %q, want %q", got, "application/vnd.forem.api-v1+json")
			}
			if got := r.Header.Get("User-Agent"); got != userAgent {
				t.Errorf("User-Agent header = %q, want %q", got, userAgent)
			}
			if got := r.URL.Query().Get("per_page"); got != "30" {
				t.Errorf("per_page = %q, want 30", got)
			}

			page := r.URL.Query().Get("page")
			requestedPages = append(requestedPages, page)

			var articles []Article
			switch page {
			case "1":
				for i := 1; i <= 30; i++ {
					articles = append(articles, Article{ID: i, Title: fmt.Sprintf("Draft %d", i)})
				}
			case "2":
				for i := 31; i <= 32; i++ {
					articles = append(articles, Article{ID: i, Title: fmt.Sprintf("Draft %d", i)})
				}
			default:
				t.Errorf("unexpected page requested: %s", page)
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(articles)
		}))
		defer srv.Close()

		var sleeps []time.Duration
		c := newTestClient(t, srv, &sleeps)
		c.pageDelay = 300 * time.Millisecond

		got, err := c.GetDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("GetDraftArticles returned error: %v", err)
		}
		if len(got) != 32 {
			t.Fatalf("len(articles) = %d, want 32", len(got))
		}
		if got[0].ID != 1 || got[31].ID != 32 {
			t.Errorf("first/last IDs = %d/%d, want 1/32", got[0].ID, got[31].ID)
		}
		if len(requestedPages) != 2 || requestedPages[0] != "1" || requestedPages[1] != "2" {
			t.Errorf("requestedPages = %v, want [1 2]", requestedPages)
		}
		if len(sleeps) != 1 || sleeps[0] != 300*time.Millisecond {
			t.Errorf("sleeps = %v, want [300ms]", sleeps)
		}
	})

	t.Run("stops on empty page after full page", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			var articles []Article
			if n == 1 {
				for i := 1; i <= 30; i++ {
					articles = append(articles, Article{ID: i})
				}
			}
			_ = json.NewEncoder(w).Encode(articles)
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		got, err := c.GetDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("GetDraftArticles error: %v", err)
		}
		if len(got) != 30 {
			t.Fatalf("len(articles) = %d, want 30", len(got))
		}
		if calls.Load() != 2 {
			t.Errorf("calls = %d, want 2", calls.Load())
		}
	})

	t.Run("invalid JSON returns parse error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{invalid json"))
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		_, err := c.GetDraftArticles(context.Background())
		if err == nil || !strings.Contains(err.Error(), "failed to parse response") {
			t.Fatalf("err = %v, want parse error", err)
		}
	})

	t.Run("context cancelled during pagination delay", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var articles []Article
			for i := 1; i <= 30; i++ {
				articles = append(articles, Article{ID: i})
			}
			_ = json.NewEncoder(w).Encode(articles)
		}))
		defer srv.Close()

		c := NewClient("test-api-key", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
		c.pageDelay = 5 * time.Second
		c.sleep = func(ctx context.Context, d time.Duration) error {
			cancel()
			return ctx.Err()
		}

		_, err := c.GetDraftArticles(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls.Load() != 1 {
			t.Errorf("calls = %d, want 1", calls.Load())
		}
	})
}

func TestGetAllArticles(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/articles/me/all" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			_ = json.NewEncoder(w).Encode([]Article{
				{ID: 10, Title: "Published", Published: true},
				{ID: 11, Title: "Draft", Published: false},
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		articles, err := c.GetAllArticles(context.Background())
		if err != nil {
			t.Fatalf("GetAllArticles error: %v", err)
		}
		if len(articles) != 2 || articles[0].ID != 10 || articles[1].ID != 11 {
			t.Errorf("unexpected articles: %+v", articles)
		}
	})

	t.Run("error and invalid JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		_, err := c.GetAllArticles(context.Background())
		if err == nil || !strings.Contains(err.Error(), "status 401") {
			t.Fatalf("err = %v, want status 401 error", err)
		}
	})
}

func TestPublishArticle(t *testing.T) {
	t.Run("sends expected PUT payload and headers", func(t *testing.T) {
		var gotPayload UpdateArticlePayload
		var gotMethod, gotPath, gotAPIKey, gotContentType string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotAPIKey = r.Header.Get("api-key")
			gotContentType = r.Header.Get("Content-Type")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("failed reading request body: %v", err)
			}
			if err := json.Unmarshal(body, &gotPayload); err != nil {
				t.Fatalf("failed unmarshaling payload: %v", err)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		tags := []string{"go", "testing"}
		err := c.PublishArticle(context.Background(), 42, "Translated Title", "# Hello\n\nBody", tags)
		if err != nil {
			t.Fatalf("PublishArticle returned error: %v", err)
		}

		if gotMethod != http.MethodPut {
			t.Errorf("method = %q, want PUT", gotMethod)
		}
		if gotPath != "/articles/42" {
			t.Errorf("path = %q, want /articles/42", gotPath)
		}
		if gotAPIKey != "test-api-key" {
			t.Errorf("api-key = %q, want test-api-key", gotAPIKey)
		}
		if gotContentType != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", gotContentType)
		}
		if gotPayload.Article.Title != "Translated Title" {
			t.Errorf("payload title = %q, want %q", gotPayload.Article.Title, "Translated Title")
		}
		if gotPayload.Article.BodyMarkdown != "# Hello\n\nBody" {
			t.Errorf("payload body = %q, want %q", gotPayload.Article.BodyMarkdown, "# Hello\n\nBody")
		}
		if gotPayload.Article.Published == nil || !*gotPayload.Article.Published {
			t.Errorf("payload published = %v, want true", gotPayload.Article.Published)
		}
		if len(gotPayload.Article.Tags) != 2 || gotPayload.Article.Tags[0] != "go" || gotPayload.Article.Tags[1] != "testing" {
			t.Errorf("payload tags = %v, want [go testing]", gotPayload.Article.Tags)
		}
	})

	t.Run("4xx error does not retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"Title is too long"}`))
		}))
		defer srv.Close()

		c := newTestClient(t, srv, nil)
		err := c.PublishArticle(context.Background(), 42, "Too Long", "Body", nil)
		if err == nil || !strings.Contains(err.Error(), "status 422") {
			t.Fatalf("err = %v, want status 422 error", err)
		}
		if calls.Load() != 1 {
			t.Errorf("calls = %d, want 1 (should not retry 422)", calls.Load())
		}
	})
}

func TestDoWithRetryStatusCodesAndRetryAfter(t *testing.T) {
	t.Run("429 respects Retry-After seconds header and succeeds", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("rate limited"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		}))
		defer srv.Close()

		var sleeps []time.Duration
		c := newTestClient(t, srv, &sleeps)
		_, err := c.GetDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls.Load() != 2 {
			t.Errorf("calls = %d, want 2", calls.Load())
		}
		if len(sleeps) != 1 || sleeps[0] != 7*time.Second {
			t.Errorf("sleeps = %v, want [7s]", sleeps)
		}
	})

	t.Run("429 respects Retry-After HTTP-date header", func(t *testing.T) {
		fixedNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", fixedNow.Add(11*time.Second).Format(http.TimeFormat))
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		}))
		defer srv.Close()

		var sleeps []time.Duration
		c := newTestClient(t, srv, &sleeps)
		c.now = func() time.Time { return fixedNow }
		_, err := c.GetDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(sleeps) != 1 || sleeps[0] != 11*time.Second {
			t.Errorf("sleeps = %v, want [11s]", sleeps)
		}
	})

	t.Run("5xx retries with default backoff and succeeds on final attempt", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("service unavailable"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"id":99,"title":"Recovered"}]`))
		}))
		defer srv.Close()

		var sleeps []time.Duration
		c := newTestClient(t, srv, &sleeps)
		articles, err := c.GetDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(articles) != 1 || articles[0].ID != 99 {
			t.Errorf("unexpected articles: %+v", articles)
		}
		if calls.Load() != 3 {
			t.Errorf("calls = %d, want 3", calls.Load())
		}
		if len(sleeps) != 2 || sleeps[0] != 3*time.Second || sleeps[1] != 6*time.Second {
			t.Errorf("sleeps = %v, want [3s 6s]", sleeps)
		}
	})

	t.Run("5xx exhausts retries and returns error", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		}))
		defer srv.Close()

		var sleeps []time.Duration
		c := newTestClient(t, srv, &sleeps)
		_, err := c.GetDraftArticles(context.Background())
		if err == nil || !strings.Contains(err.Error(), "status 500") {
			t.Fatalf("err = %v, want status 500 error", err)
		}
		if calls.Load() != maxRetries {
			t.Errorf("calls = %d, want %d", calls.Load(), maxRetries)
		}
		if len(sleeps) != maxRetries-1 {
			t.Errorf("len(sleeps) = %d, want %d", len(sleeps), maxRetries-1)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errReader) Close() error             { return nil }

func TestDoWithRetryTransportAndBodyErrors(t *testing.T) {
	t.Run("retries transport error then succeeds", func(t *testing.T) {
		var calls atomic.Int32
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return nil, errors.New("temporary network glitch")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`[]`)),
					Header:     make(http.Header),
				}, nil
			}),
		}

		var sleeps []time.Duration
		c := NewClient("key", WithBaseURL("https://example.test"), WithHTTPClient(httpClient))
		c.sleep = func(ctx context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return ctx.Err()
		}

		_, err := c.GetDraftArticles(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls.Load() != 2 {
			t.Errorf("calls = %d, want 2", calls.Load())
		}
		if len(sleeps) != 1 || sleeps[0] != 2*time.Second {
			t.Errorf("sleeps = %v, want [2s]", sleeps)
		}
	})

	t.Run("exhausts transport errors", func(t *testing.T) {
		var calls atomic.Int32
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("connection refused")
			}),
		}

		c := NewClient("key", WithBaseURL("https://example.test"), WithHTTPClient(httpClient))
		c.sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }

		_, err := c.GetDraftArticles(context.Background())
		if err == nil || !strings.Contains(err.Error(), "failed to execute request") {
			t.Fatalf("err = %v, want execute request error", err)
		}
		if calls.Load() != maxRetries {
			t.Errorf("calls = %d, want %d", calls.Load(), maxRetries)
		}
	})

	t.Run("retries body read error and eventually fails", func(t *testing.T) {
		var calls atomic.Int32
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       errReader{},
					Header:     make(http.Header),
				}, nil
			}),
		}

		c := NewClient("key", WithBaseURL("https://example.test"), WithHTTPClient(httpClient))
		c.sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }

		_, err := c.GetDraftArticles(context.Background())
		if err == nil || !strings.Contains(err.Error(), "failed to read response body") {
			t.Fatalf("err = %v, want read body error", err)
		}
		if calls.Load() != maxRetries {
			t.Errorf("calls = %d, want %d", calls.Load(), maxRetries)
		}
	})
}

func TestDoWithRetryContextCancellation(t *testing.T) {
	t.Run("already cancelled context fails immediately", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		c := NewClient("test-api-key", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
		_, err := c.GetDraftArticles(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Errorf("calls = %d, want 0", calls.Load())
		}
	})

	t.Run("context cancelled during real retry backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			// Cancel context shortly after the 429 is returned so real wait() unblocks via ctx.Done().
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
		}))
		defer srv.Close()

		c := NewClient("test-api-key", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
		start := time.Now()
		_, err := c.GetDraftArticles(ctx)
		elapsed := time.Since(start)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls.Load() != 1 {
			t.Errorf("calls = %d, want 1", calls.Load())
		}
		if elapsed > 2*time.Second {
			t.Errorf("cancellation took %v, expected prompt exit", elapsed)
		}
	})
}
