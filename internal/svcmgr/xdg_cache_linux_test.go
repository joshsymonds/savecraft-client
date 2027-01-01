package svcmgr

import (
	"os"
	"strings"
	"testing"
)

func TestServiceQuotedCacheProfile(t *testing.T) {
	for _, tc := range []struct{ name, encoded, want, wrong string }{
		{"final space", "Plugin Cache ", "Plugin Cache ", "Plugin Cache"},
		{"escaped quotes", `Plugin \"Cache\"`, `Plugin "Cache"`, `Plugin \"Cache\"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearServiceEnvironment(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", home+"/new")
			t.Setenv("SAVECRAFT_CACHE_DIR", home+"/other")
			cfg := Config{Name: "savecraft-daemon", AppName: "savecraft"}
			encoded := home + "/" + tc.encoded
			writeFixture(
				t,
				home+"/new/savecraft/env",
				"SAVECRAFT_AUTH_TOKEN=fixture\nSAVECRAFT_CACHE_DIR=\""+encoded+"\"\n",
			)
			binary := home + "/.local/bin/" + cfg.Name
			if err := install(cfg, binary, func(string, ...string) ([]byte, error) { return nil, nil }); err != nil {
				t.Fatal(err)
			}
			unit, err := os.ReadFile(unitFilePath(cfg))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{
				`ReadWritePaths="` + encoded + `"`,
				`Environment="SAVECRAFT_CACHE_DIR=` + encoded + `"`,
				`Environment="XDG_CONFIG_HOME=` + home + `/new"`,
			} {
				if !strings.Contains(string(unit), "\n"+line+"\n") {
					t.Errorf("missing %q in unit:\n%s", line, unit)
				}
			}
			if _, err := os.Stat(home + "/" + tc.want + "/updates"); err != nil {
				t.Error(err)
			}
			for _, sibling := range []string{tc.wrong, "other"} {
				if _, err := os.Stat(home + "/" + sibling); !os.IsNotExist(err) {
					t.Errorf("unexpected cache %q, stat error %v", sibling, err)
				}
			}
		})
	}
}
