// A WASI command that exits with all progress and the result in one write.
package main

import (
	"os"
	"strings"
)

func main() {
	const status = `{"type":"status","message":"working"}` + "\n"
	const last = `{"type":"status","message":"finished"}` + "\n"
	const result = `{"type":"result","identity":{"gameId":"burst","saveName":"Hero"}}` + "\n"
	if _, err := os.Stdout.WriteString(strings.Repeat(status, 31) + last + result); err != nil {
		os.Exit(1)
	}
}
