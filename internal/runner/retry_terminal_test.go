package runner

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestOnlyFinalRecordAuthorizesSnapshot(t *testing.T) {
	const prefix = `{"type":"result","identity":{"gameId":"g","saveName":"S"},"sections":`
	empty := prefix + "{}}\n"
	for _, last := range []string{prefix + "[]}\n", prefix + "{", `{"type":"status","message":"unfinished"}`} {
		state, err := (&WazeroRunner{}).parsePluginOutput(strings.NewReader(empty+last), nil)
		if state != nil || err == nil {
			t.Fatalf("accepted earlier empty snapshot before %q: %v, %v", last, state, err)
		}
	}
}

func TestRetiredScanStopsBeforeGuestExecution(t *testing.T) {
	ctx := t.Context()
	wr, err := NewWazeroRunner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer wr.Close(ctx)
	wasm := buildPlugin(t, filepath.Join("testdata", "terminal"))
	if err := wr.LoadPlugin(ctx, "g", wasm, nil); err != nil {
		t.Fatal(err)
	}
	module := wr.modules["g"]
	checked := false
	current := func() bool {
		checked = true
		if module.refs.Load() != 2 {
			t.Fatal("checked before pinning the module")
		}
		return false
	}
	_, err = wr.RunIfCurrent(ctx, "g", "S", nil, nil, current)
	if !checked || err == nil || wr.counter.Load() != 0 || module.refs.Load() != 1 {
		t.Fatal("retired scan started the guest or leaked the pinned module")
	}
}
