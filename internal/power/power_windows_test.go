package power

import (
	"testing"
	"time"
)

func TestPostedResumeAndStop(t *testing.T) {
	resumed, stop := Monitor(t.Context())
	var hwnd uintptr
	windowChMu.RLock()
	for handle, ch := range windowChs {
		if ch == resumed {
			hwnd = handle
			break
		}
	}
	windowChMu.RUnlock()
	if hwnd == 0 {
		t.Fatal("power window not registered")
	}
	if ok, _, err := procPostMessage.Call(hwnd, wmPowerBroadcast, pbtAPMResumeAutomatic, 0); ok == 0 {
		t.Fatal(err)
	}
	select {
	case <-resumed:
	case <-time.After(5 * time.Second):
		t.Error("posted resume did not reach monitor")
	}
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("posted WM_CLOSE did not stop message pump")
	}
}
