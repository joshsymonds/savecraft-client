package envfile_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
)

func TestRead(t *testing.T) {
	t.Parallel()

	t.Run("reads key=value pairs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "env")

		if err := os.WriteFile(path, []byte("FOO=bar\nBAZ=qux\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		vars, err := envfile.Read(path)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if vars["FOO"] != "bar" {
			t.Errorf("FOO = %q, want %q", vars["FOO"], "bar")
		}
		if vars["BAZ"] != "qux" {
			t.Errorf("BAZ = %q, want %q", vars["BAZ"], "qux")
		}
	})

	t.Run("skips comments and blank lines", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "env")

		if err := os.WriteFile(path, []byte("# comment\n\nFOO=bar\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		vars, err := envfile.Read(path)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vars) != 1 {
			t.Errorf("got %d vars, want 1", len(vars))
		}
	})

	t.Run("returns empty map for missing file", func(t *testing.T) {
		t.Parallel()

		vars, err := envfile.Read("/nonexistent/path/env")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vars) != 0 {
			t.Errorf("got %d vars, want 0", len(vars))
		}
	})

	t.Run("handles values with equals signs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "env")

		if err := os.WriteFile(path, []byte("FOO=bar=baz\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		vars, err := envfile.Read(path)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if vars["FOO"] != "bar=baz" {
			t.Errorf("FOO = %q, want %q", vars["FOO"], "bar=baz")
		}
	})

	t.Run("skips lines without equals sign", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "env")

		if err := os.WriteFile(path, []byte("NOEQUALS\nFOO=bar\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		vars, err := envfile.Read(path)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vars) != 1 {
			t.Errorf("got %d vars, want 1", len(vars))
		}
		if vars["FOO"] != "bar" {
			t.Errorf("FOO = %q, want %q", vars["FOO"], "bar")
		}
	})
}

func TestWrite(t *testing.T) {
	t.Parallel()

	t.Run("writes key=value pairs and reads them back", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "env")

		err := envfile.Write(path, map[string]string{
			"SAVECRAFT_AUTH_TOKEN": "sav_abc123",
			"SAVECRAFT_SERVER_URL": "https://api.savecraft.gg",
		})
		if err != nil {
			t.Fatalf("write: %v", err)
		}

		vars, err := envfile.Read(path)
		if err != nil {
			t.Fatalf("read back: %v", err)
		}
		if vars["SAVECRAFT_AUTH_TOKEN"] != "sav_abc123" {
			t.Errorf("token = %q, want %q", vars["SAVECRAFT_AUTH_TOKEN"], "sav_abc123")
		}
		if vars["SAVECRAFT_SERVER_URL"] != "https://api.savecraft.gg" {
			t.Errorf("url = %q, want %q", vars["SAVECRAFT_SERVER_URL"], "https://api.savecraft.gg")
		}
	})

	t.Run("creates parent directories", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "nested", "deep", "env")

		err := envfile.Write(path, map[string]string{"FOO": "bar"})
		if err != nil {
			t.Fatalf("write: %v", err)
		}

		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("file not created: %v", statErr)
		}
	})

	t.Run("sets restrictive permissions", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "env")

		err := envfile.Write(path, map[string]string{"TOKEN": "secret"})
		if err != nil {
			t.Fatalf("write: %v", err)
		}

		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatalf("stat: %v", statErr)
		}
		checkEnvFileMode(t, info)
	})
}

func TestConfigDir(t *testing.T) {
	t.Parallel()

	dir := envfile.ConfigDir("savecraft")
	if dir == "" {
		t.Error("ConfigDir returned empty string")
	}
}

func TestConfigDirXDG(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/custom/config")

	dir := envfile.ConfigDir("savecraft")
	if dir != "/custom/config/savecraft" {
		t.Errorf("ConfigDir = %q, want /custom/config/savecraft", dir)
	}
}

func TestConfigDirXDG_Staging(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/custom/config")

	dir := envfile.ConfigDir("savecraft-staging")
	if dir != "/custom/config/savecraft-staging" {
		t.Errorf("ConfigDir = %q, want /custom/config/savecraft-staging", dir)
	}
}

func TestEnvFilePath(t *testing.T) {
	t.Parallel()

	path := envfile.EnvFilePath("savecraft")
	if path == "" {
		t.Error("EnvFilePath returned empty string")
	}
	if filepath.Base(path) != "env" {
		t.Errorf("basename = %q, want %q", filepath.Base(path), "env")
	}
}

func TestEnvFilePath_Staging(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/custom/config")

	path := envfile.EnvFilePath("savecraft-staging")
	want := "/custom/config/savecraft-staging/env"
	if path != want {
		t.Errorf("EnvFilePath = %q, want %q", path, want)
	}
}

func TestAtomicRewriteOfTemplate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte("OLD=1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// On Windows, os.Stat can defer looking up the file ID until SameFile,
	// when the path would already refer to the replacement.
	original, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := original.Stat()
	if closeErr := original.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	lock, err := envfile.LockRegistration(path)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := envfile.Write(path, map[string]string{"NEW": "2"})
	// Setup and the daemon must still exclude each other after the env
	// inode changes. Closing the handle lets the next registration proceed.
	if second, lockErr := envfile.LockRegistration(path); lockErr == nil {
		_ = second.Close()
		t.Error("replacement released the registration lock")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	next, err := envfile.LockRegistration(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(prior, after) {
		t.Error("rewrote the template in place")
	}
	checkEnvFileMode(t, after)
	vars, err := envfile.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(vars) != 1 || vars["NEW"] != "2" {
		t.Errorf("rewritten configuration = %v, want only NEW=2", vars)
	}
}

func checkEnvFileMode(t *testing.T, info os.FileInfo) {
	t.Helper()
	mode := info.Mode().Perm()
	if runtime.GOOS == "windows" {
		// Mode reflects the read-only attribute. Privacy comes from the inherited ACL.
		if mode&0o200 == 0 {
			t.Error("configuration file is read-only")
		}
		return
	}
	if mode != 0o600 {
		t.Errorf("permissions = %o, want 600", mode)
	}
}
