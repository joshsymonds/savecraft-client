//go:build windows

package main

import (
	"fmt"
	"runtime"
	"sync"

	webview2 "github.com/jchv/go-webview2"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

// showPairingDialog returns the user's choice after the window has closed.
// Keep HTTP and browser calls out of the WebView message pump.
func showPairingDialog(link *localapi.LinkResponse, paired <-chan struct{}) (bool, error) {
	// Pin this goroutine to a single OS thread for the lifetime of the dialog.
	// WebView2 uses COM (STA) and its message pump must run on the same thread
	// that created the window. Without this, Go's scheduler can migrate the
	// goroutine between OS threads, causing SetHtml/Run to silently fail
	// (blank window).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	html, err := renderDialogHTML(link.LinkCode)
	if err != nil {
		return false, fmt.Errorf("render dialog HTML: %w", err)
	}

	if !activeOffer(link, paired) {
		return false, nil
	}
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title:   "Savecraft",
			IconId:  1,
			Width:   420,
			Height:  480,
			Center:  true,
			Topmost: true,
		},
	})
	if w == nil {
		return false, fmt.Errorf("webview2 not available")
	}

	// Fixed size, no resize.
	w.SetSize(420, 480, webview2.HintFixed)

	// The pinned WebView implementation's Destroy posts WM_CLOSE. Pump
	// that message even on setup failure and avoid posting a second close after Run returns.
	var once sync.Once
	clicked := false
	closeWindow := func(open bool) {
		once.Do(func() {
			clicked = open
			w.Destroy()
		})
	}
	bindErr := w.Bind("openLink", func() { closeWindow(true) })
	if bindErr == nil {
		bindErr = w.Bind("closeDialog", func() { closeWindow(false) })
	}
	if bindErr != nil || !activeOffer(link, paired) {
		closeWindow(false)
	} else {
		w.SetHtml(html)
	}

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-paired:
			closeWindow(false)
		case <-done:
		}
	}()
	w.Run()
	close(done)
	<-stopped
	if bindErr != nil {
		return false, fmt.Errorf("bind pairing controls: %w", bindErr)
	}
	return clicked, nil
}
