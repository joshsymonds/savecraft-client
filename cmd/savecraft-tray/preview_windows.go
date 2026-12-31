//go:build windows

package main

import (
	"context"
	"fmt"
	"html"
	"runtime"
	"sync"

	webview2 "github.com/jchv/go-webview2"
)

// Use the same WebView2 runtime and close path as the pairing dialog.
// Text stays in memory. Closing the window never implies consent.
func previewDiagnostics(ctx context.Context, text string) (bool, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus:     true,
		WindowOptions: webview2.WindowOptions{Title: "Savecraft diagnostics", Width: 780, Height: 560, Center: true},
	})
	if w == nil {
		return false, fmt.Errorf("WebView2 unavailable")
	}
	// Destroy posts WM_CLOSE. Consume that message on this thread even
	// if binding fails. A cancellation cannot override the first choice.
	var once sync.Once
	approved := false
	finish := func(copyText bool) {
		once.Do(func() {
			approved = copyText
			w.Destroy()
		})
	}
	if err := w.Bind("finish", finish); err != nil {
		finish(false)
		w.Run()
		return false, fmt.Errorf("bind preview: %w", err)
	}
	w.SetHtml(`<!doctype html><meta charset="utf-8"><style>
 body{font:16px system-ui;display:flex;flex-direction:column;height:100vh;box-sizing:border-box;margin:0;padding:20px}
 pre{overflow:auto;background:#f2f4f7;white-space:pre-wrap;overflow-wrap:anywhere;padding:12px;flex:1;font-size:13px}
 button{font:inherit;padding:6px 16px;margin-right:8px}</style>
 <strong>Review sanitized diagnostics before sharing</strong>
 <pre>` + html.EscapeString(text) + `</pre>
 <div><button autofocus onclick="finish(false)">Cancel</button><button onclick="finish(true)">Copy to clipboard</button></div>`)
	stop := context.AfterFunc(ctx, func() { finish(false) })
	w.Run()
	stop()
	// A title-bar close carries no consent and must not post a second close.
	once.Do(func() {})
	return approved && ctx.Err() == nil, nil
}
