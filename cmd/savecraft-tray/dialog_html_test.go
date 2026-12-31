//go:build windows

package main

import (
	"strings"
	"testing"
)

func TestRenderDialogHTMLContainsCode(t *testing.T) {
	html, err := renderDialogHTML("X9K-42M")
	if err != nil {
		t.Fatalf("renderDialogHTML: %v", err)
	}

	if !strings.Contains(html, "X9K-42M") {
		t.Error("rendered HTML should contain the link code")
	}
}

func TestDialogAssets(t *testing.T) {
	for _, name := range []string{"pair", "diagnostics"} {
		page, err := renderPage(name, "ABC-123")
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 1<<20 || strings.Contains(page, "{{") || strings.Contains(page, "https:") {
			t.Fatalf("%s must be self-contained, fully rendered and fit in WebView2 (%d bytes)", name, len(page))
		}
		if strings.Count(page, "data:font/woff2;base64,") != 2 ||
			!strings.Contains(page, "data:image/svg+xml;base64,") {
			t.Fatalf("%s is missing its offline brand assets", name)
		}
		animated := strings.Contains(page, "data:video/webm;base64,")
		if animated != (name == "pair") {
			t.Fatalf("unexpected animation in %s", name)
		}
		if animated &&
			(!strings.Contains(page, "prefers-reduced-motion") || !strings.Contains(page, "poster=\"data:image/webp;base64,")) {
			t.Fatal("missing reduced motion fallback")
		}
	}
}

func TestReportRemainsLiteral(t *testing.T) {
	page, err := renderPage("diagnostics", "</pre>{{file:unknown}}<button>")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page, "&lt;/pre&gt;{{file:unknown}}&lt;button&gt;") {
		t.Fatal("report must remain escaped text")
	}
}

func TestRenderDialogHTMLEscapesSpecialChars(t *testing.T) {
	html, err := renderDialogHTML(`<script>alert("xss")</script>`)
	if err != nil {
		t.Fatalf("renderDialogHTML: %v", err)
	}

	if strings.Contains(html, `<script>alert("xss")</script>`) {
		t.Error("rendered HTML should escape HTML special characters in code")
	}
}
