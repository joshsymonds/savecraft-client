package main

import "testing"

func TestMixedUpdateTitles(t *testing.T) {
	b := bootStatus{
		PendingVersion: "2",
		UpdateFailure:  "daemon failed. Check disk space, tray failed. private-path",
	}
	title, action := updateTitles(b, "Uploads pending")
	if title != "Uploads pending — Daemon and tray updates failed" || action != "Retry Both Updates and Restart" {
		t.Fatalf("status %q, action %q", title, action)
	}
}
