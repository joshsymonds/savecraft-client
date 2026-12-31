package envfile

import (
	"fmt"
	"os"
	"strconv"
)

// StatusPort mirrors daemon startup's process, saved, then compiled defaults.
func StatusPort(app, fallback string) (string, error) {
	port := os.Getenv("SAVECRAFT_STATUS_PORT")
	if port == "" {
		vars, err := Read(EnvFilePath(app))
		if err != nil {
			return "", err
		}
		port = vars["SAVECRAFT_STATUS_PORT"]
	}
	if port == "" {
		port = fallback
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", fmt.Errorf("invalid SAVECRAFT_STATUS_PORT %q", port)
	}
	return port, nil
}
