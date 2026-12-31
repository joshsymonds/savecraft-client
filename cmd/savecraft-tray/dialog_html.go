//go:build windows

package main

import (
	"embed"
	"encoding/base64"
	"fmt"
	"html"
	"strings"
)

// Only packaged resources are used. Linked startup never reads or encodes
// them, and the diagnostics preview doesn't load Athena's animation.
//
//go:embed windows/*.html windows/*.css fonts/*.woff2 fonts/*-license.txt assets/*.svg assets/*.webp assets/*.webm
var dialogFiles embed.FS

func renderDialogHTML(code string) (string, error) {
	return renderPage("pair", code)
}

// The only dynamic slot in either window is an escaped text node. Substitute
// it last so even a report containing template markers stays literal.
func renderPage(name, text string) (string, error) {
	page, err := dialogFiles.ReadFile("windows/" + name + ".html")
	if err != nil {
		return "", fmt.Errorf("read dialog: %w", err)
	}
	style, err := dialogFiles.ReadFile("windows/base.css")
	if err != nil {
		return "", fmt.Errorf("read dialog styles: %w", err)
	}
	source := strings.Replace(string(page), "{{styles}}", string(style), 1)
	var output strings.Builder
	for {
		before, rest, ok := strings.Cut(source, "{{file:")
		output.WriteString(before)
		if !ok {
			break
		}
		path, tail, _ := strings.Cut(rest, "}}")
		data, readErr := dialogFiles.ReadFile(path)
		if readErr != nil {
			return "", fmt.Errorf("read dialog asset: %w", readErr)
		}
		output.WriteString(base64.StdEncoding.EncodeToString(data))
		source = tail
	}
	return strings.Replace(output.String(), "{{text}}", html.EscapeString(text), 1), nil
}
