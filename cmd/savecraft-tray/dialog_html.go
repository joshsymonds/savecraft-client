//go:build windows

package main

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"strings"
	"sync"
)

var (
	//go:embed fonts/press-start-2p.woff2
	fontPressStart2P []byte

	//go:embed fonts/rajdhani-600.woff2
	fontRajdhani600 []byte

	//go:embed fonts/rajdhani-700.woff2
	fontRajdhani700 []byte

	// Keep font encoding and template compilation off the normal linked startup path.
	dialogTmpl = sync.OnceValue(func() *template.Template { //nolint:gochecknoglobals // immutable, lazy template cache
		page := strings.NewReplacer(
			"{{.FontPressStart2P}}", base64.StdEncoding.EncodeToString(fontPressStart2P),
			"{{.FontRajdhani600}}", base64.StdEncoding.EncodeToString(fontRajdhani600),
			"{{.FontRajdhani700}}", base64.StdEncoding.EncodeToString(fontRajdhani700),
		).Replace(dialogTemplate)
		return template.Must(template.New("dialog").Parse(page))
	})
)

// Only the code is dynamic. Keep it in an escaped HTML text context.
func renderDialogHTML(code string) (string, error) {
	var buf strings.Builder
	tmpl := dialogTmpl()

	if err := tmpl.Execute(&buf, code); err != nil {
		return "", fmt.Errorf("execute dialog template: %w", err)
	}
	return buf.String(), nil
}

const dialogTemplate = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<style>
  @font-face {
    font-family: 'Press Start 2P';
    src: url('data:font/woff2;base64,{{.FontPressStart2P}}') format('woff2');
    font-weight: 400;
    font-style: normal;
    font-display: block;
  }
  @font-face {
    font-family: 'Rajdhani';
    src: url('data:font/woff2;base64,{{.FontRajdhani600}}') format('woff2');
    font-weight: 600;
    font-style: normal;
    font-display: block;
  }
  @font-face {
    font-family: 'Rajdhani';
    src: url('data:font/woff2;base64,{{.FontRajdhani700}}') format('woff2');
    font-weight: 700;
    font-style: normal;
    font-display: block;
  }

  * { box-sizing: border-box; margin: 0; padding: 0; }

  body {
    min-height: 100vh;
    background: #05071a;
    color: #e8e0d0;
    font-family: 'Rajdhani', sans-serif;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    -webkit-font-smoothing: antialiased;
  }

  .container {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: min(32px, 6vh);
    padding: 16px;
    animation: fade-in 0.4s ease-out;
  }

  /* ── Logo ──────────────────────────────── */

  .logo {
    font-family: 'Press Start 2P', monospace;
    font-size: 18px;
    color: #c8a84e;
    letter-spacing: 6px;
    text-align: center;
  }

  .subtitle {
    font-family: 'Rajdhani', sans-serif;
    font-size: 18px;
    font-weight: 600;
    color: #a0a8cc;
    text-align: center;
    margin-top: 8px;
  }

  /* ── Code display ─────────────────────── */

  .code-section {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 10px;
  }

  .code-label {
    font-size: 16px;
    font-weight: 600;
    color: #a0a8cc;
    letter-spacing: 1px;
    text-transform: uppercase;
  }

  .code-value {
    font-family: 'Press Start 2P', monospace;
    font-size: 28px;
    color: #e8c86e;
    letter-spacing: 8px;
    padding: 16px 28px;
    background: rgba(200, 168, 78, 0.08);
    border: 1px solid rgba(200, 168, 78, 0.25);
    border-radius: 6px;
    text-align: center;
  }

  /* ── Button ───────────────────────────── */

  .link-btn {
    font-family: 'Press Start 2P', monospace;
    font-size: 11px;
    color: #05071a;
    letter-spacing: 1px;
    background: linear-gradient(135deg, #c8a84e, #e8c86e);
    border: none;
    border-radius: 4px;
    padding: 14px 32px;
    cursor: pointer;
    transition: all 0.2s;
    text-transform: uppercase;
  }

  .link-btn:hover {
    background: linear-gradient(135deg, #e8c86e, #f0d888);
    transform: translateY(-1px);
    box-shadow: 0 4px 16px rgba(200, 168, 78, 0.3);
  }

  .link-btn:active {
    transform: translateY(0);
  }

  /* ── Close link ───────────────────────── */

  .close-link {
    font-size: 14px;
    color: #a0a8cc;
    text-decoration: none;
    cursor: pointer;
    transition: color 0.15s;
    border: none;
    background: none;
    font-family: 'Rajdhani', sans-serif;
  }

  .close-link:hover {
    color: #e8e0d0;
  }

  /* ── Decorative border ────────────────── */

  .border-glow {
    position: fixed;
    top: 0;
    left: 0;
    right: 0;
    height: 2px;
    background: linear-gradient(90deg, transparent, #c8a84e, transparent);
  }

  /* ── Animations ───────────────────────── */

  @keyframes fade-in {
    from { opacity: 0; transform: translateY(10px); }
    to   { opacity: 1; transform: translateY(0); }
  }

</style>
</head>
<body>
  <div class="border-glow"></div>
  <div class="container">
    <div>
      <div class="logo">SAVECRAFT</div>
      <div class="subtitle">Installed successfully</div>
    </div>

    <div class="code-section">
      <span class="code-label">Your link code</span>
      <div class="code-value">{{.}}</div>
    </div>

    <button id="link-btn" class="link-btn" onclick="openLink()">Link Account</button>
    <button class="close-link" onclick="closeDialog()">Skip for now</button>
  </div>
</body>
</html>`
