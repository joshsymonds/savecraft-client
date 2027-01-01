package cmd

import (
	"context"
	"fmt"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func activateDaemon(ctx context.Context, cfg svcmgr.Config, client *localapi.Client, _ bool, generation string) error {
	if generation != "" {
		active, err := awaitActivation(ctx, client, generation, func() (bool, error) {
			saved, err := envfile.Read(envfile.EnvFilePath(cfg.AppName))
			if err != nil || saved[envGeneration] != generation {
				return false, fmt.Errorf("registration no longer current")
			}
			return svcmgr.DaemonRunning(cfg.AppName)
		})
		if err != nil {
			return &commandError{retireAdvice, err}
		}
		if active {
			return nil
		}
	}
	if err := svcmgr.Control(cfg, "start"); err != nil {
		return fmt.Errorf("launch daemon: %w", err)
	}
	return nil
}
