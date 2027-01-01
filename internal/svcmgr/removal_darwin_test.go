package svcmgr

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
)

func TestRemovalManualDaemon(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	cfg := Config{AppName: "savecraft", Name: "savecraft-daemon"}
	path := envfile.EnvFilePath(cfg.AppName)
	if err := envfile.Write(path, map[string]string{"SAVECRAFT_AUTH_TOKEN": "fixture"}); err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{"savecraft-daemon", "savecraft-daemon-darwin-amd64", "savecraft-daemon-darwin-arm64"} {
		run := func(name string, _ ...string) ([]byte, error) {
			if name != "/bin/ps" {
				t.Fatal("unexpected service command")
			}
			return fmt.Appendf(nil, "%d /cli\n%d /external/%s\n", os.Getpid(), os.Getpid()+1, image), nil
		}
		if err := doUninstall(
			cfg,
			os.Stdout,
			removalSystem{run: run},
			func(map[string]string) { t.Fatalf("deregistered running %s", image) },
		); err == nil {
			t.Errorf("accepted running %s without plist", image)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}
