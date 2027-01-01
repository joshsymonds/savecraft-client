package runner

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestStatusBurstDoesNotBlockNextParse(t *testing.T) {
	wasm := buildPlugin(t, filepath.Join("testdata", "statusburst"))
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		wr, err := NewWazeroRunner(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer wr.Close(ctx)
		if err := wr.LoadPlugin(ctx, "burst", wasm, nil); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		for _, file := range []string{"first.sav", "second.sav"} {
			var sent []string
			state, err := wr.Run(ctx, "burst", file, nil, func(message string) {
				time.Sleep(2500 * time.Millisecond)
				sent = append(sent, message)
			})
			if err != nil || state == nil || state.Identity.SaveName != "Hero" {
				t.Fatalf("%s: %v, %v", file, state, err)
			}
			if !slices.Equal(sent, []string{"working", "finished"}) {
				t.Fatalf("%s: sent %v", file, sent)
			}
		}
		if time.Since(start) >= defaultParseTimeout {
			t.Fatal("progress held up the second save until the deadline")
		}

		// Even a single stalled send must not keep the runner waiting.
		stall, release := context.WithTimeout(ctx, 2*defaultParseTimeout)
		defer release()
		start = time.Now()
		_, err = wr.Run(ctx, "burst", "stalled.sav", nil, func(string) { <-stall.Done() })
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > defaultParseTimeout {
			t.Fatalf("stalled callback: %v after %v", err, time.Since(start))
		}
	})
}
