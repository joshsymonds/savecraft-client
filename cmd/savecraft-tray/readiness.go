package main

import (
	"context"
	"fmt"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

// Older daemons omit linked. Never infer it from a running process or a 404.
type bootStatus localapi.BootResponse

func (b bootStatus) ready() bool {
	return b.State == localapi.StateRunning || b.State == localapi.StateRegistered
}

func (b bootStatus) confirmed() bool {
	return b.State == localapi.StateRunning && b.Linked
}

func readBoot(ctx context.Context, client *localapi.Client) (bootStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	b, err := client.Boot(ctx)
	if err != nil {
		return bootStatus{}, fmt.Errorf("read daemon readiness: %w", err)
	}
	return bootStatus(*b), nil
}

func validLink(code, url, expiry string, now time.Time) bool {
	return localapi.LinkResponse{LinkCode: code, LinkURL: url, ExpiresAt: expiry}.ValidAt(now)
}
