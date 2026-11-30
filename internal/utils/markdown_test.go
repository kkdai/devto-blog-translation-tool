package utils

import "testing"

func TestHasFrontmatter(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{
			name:    "standard YAML frontmatter",
			content: "---\ntitle: Hello\ntags: go\n---\n\n# Body",
			want:    true,
		},
		{
			name:    "frontmatter with trailing spaces on delimiters",
			content: "---   \ntitle: Hello\n---  \nBody",
			want:    true,
		},
		{
			name:    "frontmatter with CRLF line endings",
			content: "---\r\ntitle: Hello\r\n---\r\nBody",
			want:    true,
		},
		{
			name:    "plain markdown without frontmatter",
			content: "# Heading\n\nSome paragraph text.",
			want:    false,
		},
		{
			name:    "horizontal rule in body is not frontmatter",
			content: "# Heading\n\n---\n\nSecond section\n---\n",
			want:    false,
		},
		{
			name:    "unclosed frontmatter",
			content: "---\ntitle: Missing closing delimiter\n# Body",
			want:    false,
		},
		{
			name:    "triple backtick block is not YAML frontmatter",
			content: "```\ntitle: Hello\n```\nBody",
			want:    false,
		},
		{
			name:    "empty string",
			content: "",
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasFrontmatter(tc.content); got != tc.want {
				t.Errorf("HasFrontmatter(%q) = %v, want %v", tc.content, got, tc.want)
			}
		})
	}
}

func TestRemoveFrontmatter(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "removes standard YAML frontmatter",
			content: "---\ntitle: Test\npublished: false\n---\n\n# Heading\n\nBody text.\n",
			want:    "# Heading\n\nBody text.",
		},
		{
			name:    "removes frontmatter with trailing spaces and CRLF",
			content: "--- \r\ntitle: Test\r\n--- \r\n# Heading",
			want:    "# Heading",
		},
		{
			name:    "removes leading triple-backtick frontmatter block",
			content: "```\ntitle: Test\ntags: go\n```\n\nActual content",
			want:    "Actual content",
		},
		{
			name:    "removes both YAML frontmatter and leading triple-backtick block",
			content: "---\ntitle: Test\n---\n```\nmeta: 1\n```\nFinal body",
			want:    "Final body",
		},
		{
			name:    "preserves body horizontal rules after frontmatter",
			content: "---\ntitle: Test\n---\nSection 1\n\n---\n\nSection 2",
			want:    "Section 1\n\n---\n\nSection 2",
		},
		{
			name:    "plain markdown without frontmatter is trimmed",
			content: "  \n# Just Markdown\n\nHello world.\n  ",
			want:    "# Just Markdown\n\nHello world.",
		},
		{
			name:    "preserves fenced code block in middle of content",
			content: "Intro\n\n```go\nfmt.Println(\"hi\")\n```\n",
			want:    "Intro\n\n```go\nfmt.Println(\"hi\")\n```",
		},
		{
			name:    "empty string",
			content: "",
			want:    "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RemoveFrontmatter(tc.content); got != tc.want {
				t.Errorf("RemoveFrontmatter(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}
