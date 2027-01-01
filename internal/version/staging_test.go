package version

import "testing"

func TestStagingRun(t *testing.T) {
	for input, want := range map[string]int{
		"0.0.0-dev.62.dc07b4a":         62,
		"0.0.0-dev.999999999.0123456":  999999999,
		"0.0.0-dev.1.0000000":          1,
		"0.0.0-dev.0.abcdef0":          0,
		"0.0.0-dev.01.abcdef0":         0,
		"0.0.0-dev.1000000000.abcdef0": 0,
		"0.0.0-dev.2.ABCDEF0":          0,
		"0.0.0-dev.2.abcdefg":          0,
		"0.0.0-dev.2.abcdef":           0,
		"0.0.0-dev.2.abcdef01":         0,
		"0.0.0-dev.2.abcdef0\n":        0,
		"2.5.5":                        0,
		"dev":                          0,
		"":                             0,
	} {
		if got := StagingRun(input); got != want {
			t.Errorf("StagingRun(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestStagingOrderIgnoresCommit(t *testing.T) {
	previous := "0.0.0-dev.61.9999999"
	staged := "0.0.0-dev.62.dc07b4a"
	if !IsNewer(staged, previous) || IsNewer(previous, staged) {
		t.Fatal("staging did not advance by workflow run")
	}
	if IsNewer("0.0.0-dev.62.9876543", staged) || IsNewer(staged, "0.0.0-dev.62.9876543") {
		t.Fatal("commit prefix broke tie between same-run builds")
	}
}
