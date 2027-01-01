package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

const setupLink = "SAVECRAFT_SETUP_LINK"

// Transfer the initial link only to the child daemon, never to disk or argv.
// Setup starts the tray separately. Do not forward a stale handoff to it.
func takeSetupLink(uuid string) *registerResult {
	raw := os.Getenv(setupLink)
	_ = os.Unsetenv(setupLink)
	id, rest, ok := strings.Cut(raw, " ")
	if !ok || uuid == "" || id != uuid {
		return nil
	}
	expiry, code, _ := strings.Cut(rest, " ")
	return &registerResult{SourceUUID: id, LinkCode: code, LinkCodeExpiresAt: expiry}
}

func startSetupDaemon(
	ctx context.Context,
	cfg svcmgr.Config,
	client *localapi.Client,
	reg *registerResult,
	generation string,
) error {
	if reg != nil {
		for _, key := range []string{envAuthToken, envUUID, envGeneration} {
			if err := os.Unsetenv(key); err != nil {
				return fmt.Errorf("clear previous credentials: %w", err)
			}
		}
		if err := os.Setenv(setupLink, reg.SourceUUID+" "+reg.LinkCodeExpiresAt+" "+reg.LinkCode); err != nil {
			return fmt.Errorf("prepare pairing: %w", err)
		}
		defer os.Unsetenv(setupLink)
	}
	return activateDaemon(ctx, cfg, client, reg != nil, generation)
}

const retireAdvice = "Credentials saved. Please exit the old daemon and rerun setup."

type activationClient interface {
	Boot(context.Context) (*localapi.BootResponse, error)
	Retire(context.Context, string) error
}

// A previous setup may have saved the new identity but failed to stop
// the old daemon. Compare the running profile on every such retry.
func shutdownStaleDaemon(ctx context.Context, client activationClient, generation string) (bool, error) {
	boot, err := client.Boot(ctx)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errIdentifying, err)
	}
	if boot.Generation == generation {
		return false, nil
	}
	if boot.Generation == "" && (boot.State == localapi.StateStarting || boot.State == localapi.StateRegistering) {
		return false, errIdentifying
	}
	if err := client.Retire(ctx, boot.Generation); err != nil {
		if errors.Is(err, localapi.ErrRegistrationChanged) {
			return false, errIdentifying
		}
		return false, fmt.Errorf("request shutdown: %w", err)
	}
	return true, nil
}

var errIdentifying = errors.New("waiting for daemon identity")

// A supervisor can acquire the mutex between samples. Once shutdown is
// requested, only observe. Never send a second stop to a replacement.
func awaitActivation(
	ctx context.Context,
	client activationClient,
	generation string,
	running func() (bool, error),
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	stopping := false
	for {
		present, err := running()
		if err != nil || !present {
			return false, err
		}
		if stopping {
			if hasGeneration(ctx, client, generation) {
				return true, nil
			}
		} else {
			stopping, err = shutdownStaleDaemon(ctx, client, generation)
			if err == nil && !stopping {
				return true, nil
			}
			if err != nil && !errors.Is(err, errIdentifying) {
				return false, err
			}
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("wait for daemon replacement: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func hasGeneration(ctx context.Context, client activationClient, generation string) bool {
	boot, err := client.Boot(ctx)
	return err == nil && boot.Generation == generation
}
