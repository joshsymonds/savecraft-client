package localapi

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"os/user"
	"runtime"
	"strings"
)

const profileHeader = "X-Savecraft-Profile"

// ProfileID returns the Windows profile header value, or an empty string on other platforms.
// Windows localhost ports are shared by all interactive users. Identify
// this app and SID without transmitting the SID. This detects mix-ups
// between installations, not malicious impersonation by local software.
func ProfileID(app string) (string, error) {
	if runtime.GOOS != "windows" {
		return "", nil
	}
	current, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("identify current user: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(current.Uid+"\x00"+app))), nil
}

// BindProfile scopes a daemon to its user and app before Start.
func (s *Server) BindProfile(app string) error {
	id, err := ProfileID(app)
	if err != nil {
		return err
	}
	if id != "" {
		s.srv.Handler = legacyReads(id, profileHandler(id, s.mux))
	}
	return nil
}

// Only profile-aware daemons recognize these control routes. A legacy
// listener would act on the original path before we could check its reply.
func profileControl(path string) bool {
	switch path {
	case repairPath, retirePath, "/update-plugins", "/restart", "/shutdown":
		return true
	}
	return false
}

func profileRead(path string) bool {
	return path == "/boot" || path == "/link" || path == "/logs"
}

// A pre-profile tray has no header. Only supply the missing identity for
// read-only requests from the same user, never override an explicit profile.
func legacyReads(id string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && profileRead(r.URL.Path) && r.Header.Values(profileHeader) == nil {
			local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
			remote, err := netip.ParseAddrPort(r.RemoteAddr)
			if ok && err == nil && sameUserPeer(local.AddrPort(), remote) {
				r.Header.Set(profileHeader, id)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func profileHandler(id string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested := r.Header.Get(profileHeader)
		path := strings.TrimPrefix(r.URL.Path, "/profile")
		// Keep unscoped status probes working.
		control := profileControl(path)
		scoped := profileRead(path) || control
		if requested != id && (requested != "" || scoped) {
			http.Error(w, "different Savecraft profile", http.StatusConflict)
			return
		}
		if control {
			r.URL.Path = path
		}
		w.Header().Set(profileHeader, id)
		next.ServeHTTP(w, r)
	})
}

// NewProfileClient uses the same identity for setup, login and repair.
func NewProfileClient(baseURL, app string) (*Client, error) {
	id, err := ProfileID(app)
	if err != nil {
		return nil, err
	}
	c := NewClient(baseURL)
	if id != "" {
		c.http.Transport = profileTransport(id)
	}
	return c, nil
}

type profileTransport string

func (id profileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	// Capture the actual connection, including keep-alive reuse and retries.
	// Only consult the Windows owner table for a missing response header.
	var conn net.Conn
	if req.Method == http.MethodGet && profileRead(req.URL.Path) {
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { conn = info.Conn }}
		ctx = httptrace.WithClientTrace(ctx, trace)
	}
	req = req.Clone(ctx)
	if profileControl(req.URL.Path) {
		req.URL.Path = "/profile" + req.URL.Path
	}
	req.Header.Set(profileHeader, string(id))
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("contact local daemon: %w", err)
	}
	if conn != nil && resp.StatusCode != http.StatusConflict && resp.Header.Values(profileHeader) == nil {
		local, localOK := conn.LocalAddr().(*net.TCPAddr)
		remote, remoteOK := conn.RemoteAddr().(*net.TCPAddr)
		if localOK && remoteOK && sameUserPeer(local.AddrPort(), remote.AddrPort()) {
			return resp, nil
		}
	}
	if resp.Header.Get(profileHeader) != string(id) {
		_ = resp.Body.Close()
		return nil, errors.New("wrong daemon on status port, check SAVECRAFT_STATUS_PORT and restart Savecraft")
	}
	return resp, nil
}
