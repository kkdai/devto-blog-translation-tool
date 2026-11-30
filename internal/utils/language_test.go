package utils

import "testing"

func TestIsEnglish(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "empty string",
			text: "",
			want: false,
		},
		{
			name: "pure English title",
			text: "Building Resilient Go Microservices",
			want: true,
		},
		{
			name: "English with brackets numbers and punctuation",
			text: "[Notes] Go 1.26: Tips, Tricks & Benchmarks!",
			want: true,
		},
		{
			name: "pure Traditional Chinese",
			text: "使用 Go 語言開發高併發系統",
			want: false,
		},
		{
			name: "pure Simplified Chinese",
			text: "深入理解分布式系统设计",
			want: false,
		},
		{
			name: "mixed English and single Chinese character",
			text: "Go Concurrency 筆記",
			want: false,
		},
		{
			name: "Japanese Hiragana",
			text: "Go言語のこんにちは世界",
			want: false,
		},
		{
			name: "Japanese Katakana",
			text: "Docker コンテナ入門",
			want: false,
		},
		{
			name: "Korean Hangul",
			text: "Kubernetes 안녕하세요",
			want: false,
		},
		{
			name: "punctuation and whitespace only",
			text: "   --- !!! ??? ...   ",
			want: false,
		},
		{
			name: "emoji only",
			text: "🚀🎉🔥",
			want: false,
		},
		{
			name: "Cyrillic text below ASCII threshold",
			text: "Привет мир",
			want: false,
		},
		{
			name: "exact 80 percent ASCII Latin boundary passes",
			text: "abcdé",
			want: true,
		},
		{
			name: "75 percent ASCII Latin below threshold fails",
			text: "abcé",
			want: false,
		},
		{
			name: "digits only considered English",
			text: "2026-05-01",
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsEnglish(tc.text); got != tc.want {
				t.Errorf("IsEnglish(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}
