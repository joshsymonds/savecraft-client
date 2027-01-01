package svcmgr

import (
	"os"
	"path/filepath"
	"testing"
)

// Both the Unix CLI and Windows helper must exclude other profiles' registrations.
func TestRemovalLinkedConfigPlan(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	paths := UninstallPaths{ConfigDir: filepath.Join(home, "config"), DataDir: filepath.Join(home, "data")}
	env := filepath.Join(paths.ConfigDir, "env")
	other := filepath.Join(home, "other")
	before := setupRegistration(t, env, "SAVECRAFT_FIXTURE_SETTING")
	if err := os.Link(env, other); err != nil {
		t.Fatal(err)
	}
	plan, err := planRemoval(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.sharedConfig || len(plan.vars) != 0 {
		t.Fatal("shared credentials available to deregistration")
	}
	if err := plan.cleanup(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{env, other} {
		if got, err := os.ReadFile(path); err != nil || string(got) != before {
			t.Errorf("changed shared profile: %v", err)
		}
	}
}
