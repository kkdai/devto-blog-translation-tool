package storage

import (
	"context"
	"testing"

	"github.com/al03034132/devto-blog-translation-tool/internal/images"
)

// Compile-time interface checks.
var (
	_ images.Uploader      = (*GCSUploader)(nil)
	_ images.ObjectChecker = (*GCSUploader)(nil)
)

func TestGCSUploader_PublicURL(t *testing.T) {
	u := &GCSUploader{bucket: "my-bucket"}
	got := u.PublicURL("devto-images/42/abc-en.png")
	want := "https://storage.googleapis.com/my-bucket/devto-images/42/abc-en.png"
	if got != want {
		t.Errorf("u.PublicURL() = %q, want %q", got, want)
	}
	if pkgGot := PublicURL("my-bucket", "devto-images/42/abc-en.png"); pkgGot != want {
		t.Errorf("PublicURL() = %q, want %q", pkgGot, want)
	}
}

func TestGCSUploader_ExistsNilClient(t *testing.T) {
	u := &GCSUploader{bucket: "my-bucket"}
	exists, err := u.Exists(context.Background(), "devto-images/42/abc-en.png")
	if err == nil {
		t.Fatal("expected error when GCS client is nil")
	}
	if exists {
		t.Errorf("expected exists=false on error")
	}
}
