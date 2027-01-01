package daemon_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/runner"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

func TestSignedInvalidFinalResult(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "terminal.wasm")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", path, "../runner/testdata/terminal")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v %s", err, out)
	}
	wasm, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	wr, err := runner.NewWazeroRunner(ctx, runner.WithVerifier(pub))
	if err != nil {
		t.Fatal(err)
	}
	defer wr.Close(ctx)
	if err := wr.LoadPlugin(ctx, "g", wasm, signing.Sign(priv, wasm)); err != nil {
		t.Fatal(err)
	}
	daemon.CheckInvalidFinalResult(t, wr)
}
