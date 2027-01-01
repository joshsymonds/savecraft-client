package daemon

import "testing"

func TestHealthResidentPages(t *testing.T) {
	for input, want := range map[string]uint64{"120 17 1": 17 * 4096, "7 0 0": 0} {
		got := residentPages([]byte(input), 4096)
		if got == nil || *got != want {
			t.Fatal(input, got)
		}
	}
	for _, input := range []string{"", "123", "1 -3", "4 x", "6 18446744073709551615"} {
		if residentPages([]byte(input), 4096) != nil {
			t.Fatal(input)
		}
	}
}
