package installer

import (
	"errors"
	"reflect"
	"testing"
)

func TestUpgrade(t *testing.T) {
	const product = "generated-code"
	old := Registration{Kind: "legacy", Product: product, Package: "old", Next: "replacement"}
	converted := Registration{Kind: "scoped", Product: product, Package: old.Next}
	current := Registration{Kind: "current", Product: "release", Package: "published"}
	for _, tc := range []struct {
		name    string
		reads   []Registration
		fail    string
		calls   []string
		success bool
	}{
		{"ambiguous", nil, "", nil, false},
		{"fresh", []Registration{{Kind: "absent"}, current}, "", []string{"install"}, true},
		{"missing next package", []Registration{{Kind: "legacy", Product: product, Package: "old"}}, "", nil, false},
		{"reused package", []Registration{{Kind: "legacy", Product: product, Package: "old", Next: "old"}}, "", nil, false},
		{"convert", []Registration{old, converted, current}, "", []string{"convert", "install"}, true},
		{"before commit", []Registration{old, converted, current}, "convert", []string{"convert"}, false},
		{"unchanged", []Registration{old, old}, "", []string{"convert"}, false},
		{"missing readback", []Registration{old}, "", []string{"convert"}, false},
		{"changed product", []Registration{old, {Kind: "scoped", Product: "other", Package: old.Next}}, "", []string{"convert"}, false},
		{"changed package", []Registration{old, {Kind: "scoped", Product: product, Package: "other"}}, "", []string{"convert"}, false},
		{"after commit", []Registration{old, converted, current}, "install", []string{"convert", "install"}, false},
		{"retry after commit", []Registration{converted, current}, "", []string{"install"}, true},
		{"lost completion", []Registration{current, current}, "", []string{"repair"}, true},
		{"stale result", []Registration{converted, converted}, "", []string{"install"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			interrupted := errors.New("interrupted")
			read := func() (Registration, error) {
				if len(tc.reads) == 0 {
					return Registration{}, errors.New("unverified")
				}
				r := tc.reads[0]
				tc.reads = tc.reads[1:]
				return r, nil
			}
			run := func(action string, _ Registration) error {
				calls = append(calls, action)
				if action == tc.fail {
					return interrupted
				}
				return nil
			}
			err := Upgrade(read, run)
			if (tc.fail != "" && !errors.Is(err, interrupted)) || (err == nil) != tc.success ||
				!reflect.DeepEqual(calls, tc.calls) {
				t.Fatalf("calls=%v err=%v", calls, err)
			}
		})
	}
}

func TestMaintenanceMatchesRegistration(t *testing.T) {
	current := Registration{Kind: "scoped", Product: "this", Version: "1.0.0"}
	old := Registration{Kind: "scoped", Product: "old", Version: current.Version}
	for _, tc := range []struct {
		actual            Registration
		detected          string
		installed, remove bool
		want              string
	}{
		{Registration{Kind: "absent"}, "", false, false, "install"},
		{old, "old", false, false, "install"},
		{old, "", false, false, ""},
		{old, "other", false, false, ""},
		{old, "old;other", false, false, ""},
		{Registration{Kind: "legacy", Product: "old"}, "old", false, false, ""},
		{current, "", true, false, "repair"},
		{current, "", true, true, "remove"},
		{current, "other", true, true, ""},
		{old, "", true, true, ""},
		{Registration{Kind: "scoped", Product: "this", Version: "2.0.0"}, "", true, false, ""},
	} {
		if got := tc.actual.Maintenance("this", "1.0.0", tc.detected, tc.installed, tc.remove); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}
