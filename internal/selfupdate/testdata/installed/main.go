// A synthetic installed daemon that completes one handoff and exits.
package main

import (
	"os"

	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
)

var version string

func main() {
	child, err := handoff.Await()
	if err != nil || !child || version == "" || handoff.Ready() != nil {
		os.Exit(1)
	}
}
