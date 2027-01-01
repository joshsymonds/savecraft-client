// Emit the synthetic NDJSON stream supplied by the test, then exit cleanly.
package main

import (
	"io"
	"os"
)

func main() {
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		os.Exit(1)
	}
}
