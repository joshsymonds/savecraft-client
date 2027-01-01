//go:build !windows

package selfupdate

import (
	"fmt"
	"os"
)

func removeRollback(path string) error {
	return clearStage(path)
}

func publish(src, target string) error {
	if err := os.Rename(src, target); err != nil {
		return fmt.Errorf("rename component: %w", err)
	}
	return nil
}
