package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"golang.org/x/sys/windows"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/loopback"
)

func processSockets(pid uint32, ipv6 bool) ([]daemonSocket, error) {
	table, err := loopback.Table(ipv6)
	if err != nil {
		return nil, fmt.Errorf("read daemon sockets: %w", err)
	}
	return daemonSockets(table, ipv6, pid)
}

// Discover the installed daemon's actual loopback listener. The incoming
// tray's default port and the current environment can both differ from it.
func daemonListener(pid uint32) (netip.AddrPort, error) {
	var addr netip.AddrPort
	for _, ipv6 := range []bool{false, true} {
		sockets, err := processSockets(pid, ipv6)
		if err != nil {
			return addr, err
		}
		for _, socket := range sockets {
			if socket.state == tcpListen {
				if addr.IsValid() {
					return addr, errors.New("ambiguous daemon listener")
				}
				addr = socket.local
			}
		}
	}
	return addr, nil
}

// Allow the accepted socket to appear in the owner table, keeping the
// connection idle until an exact match is visible.
func ownsConnection(ctx context.Context, pid uint32, process windows.Handle, peer daemonSocket) bool {
	for !exited(process) {
		sockets, err := processSockets(pid, peer.local.Addr().Is6())
		if err != nil {
			return false
		}
		if slices.Contains(sockets, peer) {
			return !exited(process)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(25 * time.Millisecond):
		}
	}
	return false
}

func shutdownDaemon(pid uint32, process windows.Handle) error {
	profile, err := localapi.ProfileID(appName)
	if err != nil {
		return fmt.Errorf("identify daemon profile: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for !exited(process) {
		addr, err := daemonListener(pid)
		if err != nil {
			return err
		}
		if addr.IsValid() {
			err = requestDaemonExit(ctx, addr, profile, func(peer daemonSocket) bool {
				return ownsConnection(ctx, pid, process, peer)
			})
			// The daemon may close the socket before the reply arrives.
			// Only the original process handle can confirm shutdown.
			state, waitErr := windows.WaitForSingleObject(process, 15000)
			if waitErr != nil || state != windows.WAIT_OBJECT_0 {
				return errors.Join(errors.New("daemon did not exit"), waitErr, err)
			}
			return nil
		}
		// A daemon just launched by the tray may still be binding its port.
		select {
		case <-ctx.Done():
			return errors.New("daemon listener unavailable")
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}
