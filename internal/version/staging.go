package version

import (
	"regexp"
	"strconv"
)

var stagingBuild = regexp.MustCompile(`^0\.0\.0-dev\.([1-9][0-9]{0,8})\.[0-9a-f]{7}$`)

// StagingRun returns the workflow run number, or zero outside the exact
// staging format produced by compute-version and accepted by daemon-assets.
func StagingRun(v string) int {
	if len(v) > len("0.0.0-dev.999999999.abcdef0") {
		return 0
	}
	parts := stagingBuild.FindStringSubmatch(v)
	if parts == nil {
		return 0
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0
	}
	return n
}
