package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestBootReadinessAndConfirmation(t *testing.T) {
	type reply struct {
		status        int
		state         localapi.State
		linked, ready bool
	}
	var next atomic.Pointer[reply]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/boot" {
			t.Error(r.URL.Path)
		}
		tc := next.Load()
		w.WriteHeader(tc.status)
		fmt.Fprintf(w, `{"state":%q`, tc.state)
		if tc.linked {
			fmt.Fprint(w, `,"linked":true`)
		}
		fmt.Fprint(w, "}")
	}))
	defer srv.Close()
	client := localapi.NewClient(srv.URL)
	for _, tc := range []reply{
		{200, localapi.StateRunning, false, true},
		{200, localapi.StateRunning, true, true},
		{200, localapi.StateRegistered, false, true},
		{200, localapi.StateStarting, false, false},
		{200, localapi.StateRegistering, false, false},
		{200, localapi.StateError, false, false},
		{503, localapi.StateRunning, true, false},
	} {
		next.Store(&tc)
		b, err := readBoot(t.Context(), client)
		if tc.status != http.StatusOK {
			if err == nil || b.ready() || b.confirmed() {
				t.Errorf("accepted failed probe: %+v err=%v", b, err)
			}
		} else if err != nil || b.State != tc.state || b.ready() != tc.ready || b.confirmed() != tc.linked {
			t.Errorf("%+v got %+v err=%v", tc, b, err)
		}
	}
}

func TestExpiredOrIncompleteCodeIsHidden(t *testing.T) {
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		code, url, expiry string
		valid             bool
	}{
		{"ABC", "http://localhost/link/ABC", "1970-01-01T00:01:41Z", true},
		{"ABC", "http://localhost/link/ABC", "1970-01-01T00:01:40Z", false},
		{"ABC", "http://localhost/link/ABC", "invalid", false},
		{"ABC", "http://localhost/link/ABC", "", false},
		{"", "http://localhost/link/ABC", "1970-01-01T00:01:41Z", false},
		{"ABC", "", "1970-01-01T00:01:41Z", false},
	} {
		if validLink(tc.code, tc.url, tc.expiry, now) != tc.valid {
			t.Error(tc)
		}
	}
}
