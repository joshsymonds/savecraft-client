package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

const osLinux = "linux"

func buildUninstallCommand(cfg svcmgr.Config) *cobra.Command {
	var noService bool
	cmd := buildUninstallWithRemover(
		cfg,
		func(ctx context.Context, cfg svcmgr.Config, out io.Writer, deregister func(map[string]string)) error {
			return svcmgr.Uninstall(ctx, cfg, out, deregister, noService)
		},
	)
	if runtime.GOOS == osLinux {
		cmd.Flags().BoolVar(&noService, "no-service", false,
			"Confirm a manual installation without a service. Checks for a user unit where systemd is available.")
	}
	return cmd
}

func buildUninstallWithRemover(
	cfg svcmgr.Config,
	remove func(context.Context, svcmgr.Config, io.Writer, func(map[string]string)) error,
) *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the daemon service and verified Savecraft files",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			err := remove(cmd.Context(), cfg, out, func(vars map[string]string) {
				deregisterSource(cmd.Context(), out, vars)
			})
			return uninstallResult(out, err)
		},
	}
}

func uninstallResult(out io.Writer, err error) error {
	if errors.Is(err, svcmgr.ErrUnverifiedService) {
		return &commandError{
			advice: "Local removal incomplete. Retry under the original login and XDG settings. " +
				"Check user manager access if systemd is present. Only manual installs support uninstall --no-service.",
			cause: err,
		}
	}
	if report, ok := errors.AsType[*svcmgr.RemovalReportError](err); ok {
		return &commandError{advice: report.Error(), cause: err}
	}
	if errors.Is(err, svcmgr.ErrMSIUpgradeRequired) {
		return &commandError{
			advice: "Automatic removal stopped. This MSI may close unrelated programs. " +
				"Do not uninstall. Run the latest signed Savecraft installer before retrying removal.",
			cause: err,
		}
	}
	if errors.Is(err, svcmgr.ErrRemovalPending) {
		return nil
	}
	if err != nil {
		return &commandError{
			advice: "Local removal incomplete. Close Savecraft, check file permissions and retry.",
			cause:  err,
		}
	}
	fmt.Fprintln(out, "Removed verified local files. Custom caches and unrecognized files are preserved.")
	return nil
}

func deregisterSource(parent context.Context, out io.Writer, vars map[string]string) {
	serverURL, token := vars[envServerURL], vars[envAuthToken]
	if serverURL == "" || token == "" {
		fmt.Fprintln(out, "Remote deregistration skipped. No saved server and token pair.")
		return
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	if requireSecureURL(serverURL, os.Getenv("SAVECRAFT_DEV") != "") == nil &&
		wsDeregister(ctx, serverURL, token) == nil {
		fmt.Fprintln(out, "Server confirmed source removal.")
	} else {
		fmt.Fprintln(out, "Warning: remote removal unconfirmed. Check the source in your account when online.")
	}
}

// wsDeregister connects to /ws/daemon, sends SourceOnline + DeregisterSource,
// and waits for the server to close the connection.
func wsDeregister(ctx context.Context, serverURL, authToken string) error {
	wsURL := strings.Replace(serverURL, "http://", "ws://", 1)
	wsURL = strings.Replace(wsURL, "https://", "wss://", 1)
	wsURL += "/ws/daemon"

	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + authToken},
		},
	})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("dial %s: %w", wsURL, err)
	}
	defer conn.CloseNow()

	// Send SourceOnline so the DO recognizes this connection.
	onlineMsg := &pb.Message{Payload: &pb.Message_SourceOnline{SourceOnline: &pb.SourceOnline{
		Version:   "uninstall",
		Platform:  runtime.GOOS + "-" + runtime.GOARCH,
		Os:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Timestamp: timestamppb.Now(),
	}}}
	onlineData, marshalErr := proto.Marshal(onlineMsg)
	if marshalErr != nil {
		return fmt.Errorf("marshal source online: %w", marshalErr)
	}
	if writeErr := conn.Write(ctx, websocket.MessageBinary, onlineData); writeErr != nil {
		return fmt.Errorf("send source online: %w", writeErr)
	}

	// Send DeregisterSource — the server will clean up and close the connection.
	deregMsg := &pb.Message{Payload: &pb.Message_DeregisterSource{DeregisterSource: &pb.DeregisterSource{}}}
	deregData, marshalErr := proto.Marshal(deregMsg)
	if marshalErr != nil {
		return fmt.Errorf("marshal deregister: %w", marshalErr)
	}
	if writeErr := conn.Write(ctx, websocket.MessageBinary, deregData); writeErr != nil {
		return fmt.Errorf("send deregister: %w", writeErr)
	}

	// SourceOnline can trigger other messages before the removal receipt.
	for {
		_, _, readErr := conn.Read(ctx)
		if readErr == nil {
			continue
		}
		var closeErr websocket.CloseError
		if errors.As(readErr, &closeErr) && closeErr.Code == websocket.StatusNormalClosure &&
			closeErr.Reason == "source removed" {
			return nil
		}
		return errors.New("server did not confirm source removal")
	}
}
