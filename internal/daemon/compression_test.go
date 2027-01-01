package daemon

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestDeliveryCompressionIsolation(t *testing.T) {
	ws := newFakeWSClient()
	ws.isConnected = true
	d := New(d2rConfig(), d2rFS(), newFakeWatcher(), d2rRunner(), ws, &fakePluginManager{}, nil, testLogger())
	var wg sync.WaitGroup
	want := map[string]bool{}
	for i := range 24 {
		payload := fmt.Sprintf("%d-%s", i, strings.Repeat("section", i*401))
		want[payload] = true
		wg.Go(func() {
			if err := d.sendCompressed([]byte(payload)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, frame := range ws.sent {
		reader, err := gzip.NewReader(bytes.NewReader(frame))
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
		if !want[string(data)] {
			t.Fatal("duplicate or contaminated frame")
		}
		delete(want, string(data))
	}
	if len(want) != 0 {
		t.Fatalf("lost %d messages", len(want))
	}
}
