package main

import (
	"strings"
	"testing"
)

func TestParseImageConcurrency(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		want     int
		wantWarn bool
	}{
		{"empty uses default", "", 2, false},
		{"valid sequential", "1", 1, false},
		{"valid parallel", "4", 4, false},
		{"zero falls back with warning", "0", 2, true},
		{"negative falls back with warning", "-3", 2, true},
		{"non-numeric falls back with warning", "abc", 2, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, warn := parseImageConcurrency(tt.raw, 2)
			if got != tt.want {
				t.Errorf("parseImageConcurrency(%q) = %d, want %d", tt.raw, got, tt.want)
			}
			if (warn != "") != tt.wantWarn {
				t.Errorf("parseImageConcurrency(%q) warn = %q, wantWarn = %v", tt.raw, warn, tt.wantWarn)
			}
		})
	}
}

func TestParseImageCache(t *testing.T) {
	tests := []struct {
		raw      string
		want     bool
		wantWarn bool
	}{
		{"", true, false},
		{"1", true, false},
		{"true", true, false},
		{"0", false, false},
		{"false", false, false},
		{"off", false, false},
		{"invalid", true, true},
	}

	for _, tt := range tests {
		got, warn := parseImageCache(tt.raw)
		if got != tt.want {
			t.Errorf("parseImageCache(%q) = %v, want %v", tt.raw, got, tt.want)
		}
		if (warn != "") != tt.wantWarn {
			t.Errorf("parseImageCache(%q) warn = %q, wantWarn = %v", tt.raw, warn, tt.wantWarn)
		}
	}
}

func TestParseImageSkipDense(t *testing.T) {
	tests := []struct {
		raw      string
		want     bool
		wantWarn bool
	}{
		{"", true, false},
		{"1", true, false},
		{"true", true, false},
		{"0", false, false},
		{"false", false, false},
		{"off", false, false},
		{"invalid", true, true},
	}

	for _, tt := range tests {
		got, warn := parseImageSkipDense(tt.raw)
		if got != tt.want {
			t.Errorf("parseImageSkipDense(%q) = %v, want %v", tt.raw, got, tt.want)
		}
		if (warn != "") != tt.wantWarn {
			t.Errorf("parseImageSkipDense(%q) warn = %q, wantWarn = %v", tt.raw, warn, tt.wantWarn)
		}
	}
}

func TestParseImageMaxCharsPerMP(t *testing.T) {
	tests := []struct {
		raw      string
		want     int
		wantWarn bool
	}{
		{"", 300, false},
		{"0", 0, false},
		{"450", 450, false},
		{"-1", 300, true},
		{"abc", 300, true},
	}

	for _, tt := range tests {
		got, warn := parseImageMaxCharsPerMP(tt.raw, 300)
		if got != tt.want {
			t.Errorf("parseImageMaxCharsPerMP(%q) = %d, want %d", tt.raw, got, tt.want)
		}
		if (warn != "") != tt.wantWarn {
			t.Errorf("parseImageMaxCharsPerMP(%q) warn = %q, wantWarn = %v", tt.raw, warn, tt.wantWarn)
		}
	}
}

func TestValidateModelName(t *testing.T) {
	tests := []struct {
		name        string
		model       string
		wantWarnSub string
	}{
		{"valid default text model", "gemini-4-neon", ""},
		{"valid default image model", "gemini-3-pro-image", ""},
		{"valid prefixed model", "models/gemini-2.5-pro", ""},
		{"empty model", "", "is empty"},
		{"whitespace only", "   ", "is empty"},
		{"contains space", "gemini 3 pro", "contains whitespace"},
		{"invalid chars", "https://gemini.example.com", "invalid characters"},
		{"non-gemini model", "gpt-4o", "does not look like a Gemini model"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warn := validateModelName("GEMINI_IMAGE_MODEL", tt.model, "gemini-3-pro-image")
			if tt.wantWarnSub == "" {
				if warn != "" {
					t.Errorf("validateModelName(%q) = %q, want empty", tt.model, warn)
				}
			} else if !strings.Contains(warn, tt.wantWarnSub) {
				t.Errorf("validateModelName(%q) = %q, want substring %q", tt.model, warn, tt.wantWarnSub)
			}
		})
	}
}
