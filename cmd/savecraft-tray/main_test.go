package main

import (
	"errors"
	"testing"
)

func TestParseLinkArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode string
		wantURL  string
	}{
		{
			name: "no flags",
			args: nil,
		},
		{
			name: "space-separated flags",
			args: []string{
				"--link-code", "ABC-123",
				"--link-url", "https://example.com/link/ABC-123",
			},
			wantCode: "ABC-123",
			wantURL:  "https://example.com/link/ABC-123",
		},
		{
			name: "equals-separated flags",
			args: []string{
				"--link-code=ABC-123",
				"--link-url=https://example.com/link/ABC-123",
			},
			wantCode: "ABC-123",
			wantURL:  "https://example.com/link/ABC-123",
		},
		{
			name:     "only link-code",
			args:     []string{"--link-code", "ABC-123"},
			wantCode: "ABC-123",
		},
		{
			name:    "only link-url",
			args:    []string{"--link-url", "https://example.com"},
			wantURL: "https://example.com",
		},
		{
			name: "link-code at end without value",
			args: []string{"--link-code"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, url := parseLinkArgs(tt.args)
			if code != tt.wantCode {
				t.Errorf("code = %q, want %q", code, tt.wantCode)
			}
			if url != tt.wantURL {
				t.Errorf("url = %q, want %q", url, tt.wantURL)
			}
		})
	}
}

func TestComponentInstallerReadiness(t *testing.T) {
	for _, mode := range []string{"ordinary", "accepted", "failed"} {
		t.Run(mode, func(t *testing.T) {
			signals := 0
			accept := func() error {
				if signals != 0 || mode == "ordinary" {
					t.Error("unexpected or late handoff")
				}
				if mode == "failed" {
					return errors.New("publication failed")
				}
				return nil
			}
			ok := publishTrayReady(mode != "ordinary", accept, func() { signals++ })
			if mode == "failed" {
				if ok || signals != 0 {
					t.Fatal("signaled installer for failed publication")
				}
			} else if !ok || signals != 1 {
				t.Fatal("missing installer readiness")
			}
		})
	}
}
