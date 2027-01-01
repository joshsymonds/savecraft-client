//go:build !windows

package cmd

import (
	"context"
	"fmt"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func activateDaemon(_ context.Context, cfg svcmgr.Config, _ *localapi.Client, changed bool, _ string) error {
	action := "start"
	if changed {
		action = "restart"
	}
	if err := svcmgr.Control(cfg, action); err != nil {
		return fmt.Errorf("%s service: %w", action, err)
	}
	return nil
}
