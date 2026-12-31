package envfile_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
)

func TestStatusPort(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"APPDATA", "HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	const app = "fixture"
	for _, tc := range []struct{ env, file, want string }{
		{"", `"19182"`, "19182"},
		{"", "", "9182"}, {"", "12345", "12345"}, {"6789", "12345", "6789"}, {"", "65536", ""}, {"0", "", ""}, {"", "1234/path", ""},
	} {
		t.Setenv("SAVECRAFT_STATUS_PORT", tc.env)
		if err := envfile.Write(
			envfile.EnvFilePath(app),
			map[string]string{"SAVECRAFT_STATUS_PORT": tc.file},
		); err != nil {
			t.Fatal(err)
		}
		got, err := envfile.StatusPort(app, "9182")
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%+v got %q, %v", tc, got, err)
		}
	}
}

func TestSupervisorReloadsSavedIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	t.Setenv("SAVECRAFT_AUTH_TOKEN", "old")
	t.Setenv("SAVECRAFT_SOURCE_UUID", "old-id")
	t.Setenv("SAVECRAFT_REGISTRATION_ID", "A")
	t.Setenv("SAVECRAFT_STATUS_PORT", "9183")
	child, err := envfile.ChildEnvironment(path)
	if err != nil || !slices.Contains(child, "SAVECRAFT_AUTH_TOKEN=old") {
		t.Fatal("lost environment-only configuration", err)
	}
	if err := envfile.Write(
		path,
		map[string]string{"SAVECRAFT_AUTH_TOKEN": "new", "SAVECRAFT_REGISTRATION_ID": "B"},
	); err != nil {
		t.Fatal(err)
	}
	child, err = envfile.ChildEnvironment(path)
	if err != nil || !slices.Contains(child, "SAVECRAFT_STATUS_PORT=9183") {
		t.Fatal("lost port", err)
	}
	for _, entry := range child {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "SAVECRAFT_AUTH_TOKEN", "SAVECRAFT_SOURCE_UUID", "SAVECRAFT_REGISTRATION_ID":
			t.Error("child inherited stale identity", key)
		}
	}
}
