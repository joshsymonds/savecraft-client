package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
)

func TestRegistrationPreservesLinuxCache(t *testing.T) {
	const app = "savecraft"
	for _, tc := range []struct{ name, encoded, want string }{
		{"final space", "Plugins ", "Plugins "},
		{"escaped quotes", `Plugin \"Cache\"`, `Plugin "Cache"`},
		{"backslashes", `Plugin \\folder\\n `, `Plugin \folder\n `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", home+"/new")
			for _, key := range []string{"SAVECRAFT_CACHE_DIR", envAuthToken, envUUID, envServerURL} {
				t.Setenv(key, "")
			}
			path := envfile.EnvFilePath(app)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			line := `SAVECRAFT_CACHE_DIR="` + home + "/" + tc.encoded + "\"\n"
			if err := os.WriteFile(path, []byte(line), 0600); err != nil {
				t.Fatal(err)
			}
			result := &registerResult{Token: "fixture-token", SourceUUID: "fixture-id"}
			if err := persistRegistration(path, "https://fixture.invalid", result, envfile.Write); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), line) {
				t.Fatalf("lost quoted cache assignment after registration, read error %v", err)
			}
			if err := loadEnvFileDefaults(app); err != nil {
				t.Fatal(err)
			}
			if os.Getenv(envAuthToken) != result.Token {
				t.Fatal("registration was not reloaded")
			}
			if got, want := pluginmgr.DefaultCacheDir(app), home+"/"+tc.want; got != want {
				t.Fatalf("cache after registration = %q, want %q", got, want)
			}
		})
	}
}
