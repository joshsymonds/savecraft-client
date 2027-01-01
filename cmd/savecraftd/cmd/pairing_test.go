package cmd

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

type pairingSocket struct {
	*wsconn.Client
	check func()
}

func (s pairingSocket) Start(ctx context.Context) {
	s.check()
	s.Client.Start(ctx)
}

// Exercise real registration, WebSocket callbacks and the HTTP API twice
// against the same disposable profile, holding back the server's reply.
func TestPairingColdBootAndRestart(t *testing.T) {
	original, present := os.LookupEnv(envGeneration)
	t.Cleanup(func() {
		if got, ok := os.LookupEnv(envGeneration); ok != present || got != original {
			t.Error("pairing fixture did not restore the registration ID")
		}
	})
	home := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "APPDATA", "LOCALAPPDATA", "USERPROFILE", "SAVECRAFT_CACHE_DIR"} {
		t.Setenv(key, home)
	}
	const app = "savecraft-fixture"
	envPath := envfile.EnvFilePath(app)
	if err := os.MkdirAll(filepath.Dir(envPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte("SAVECRAFT_SOURCE_ID=fixture pc\nOTHER=retained\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAVECRAFT_SOURCE_ID", "")
	t.Setenv("OTHER", "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	expiry := timestamppb.New(time.Now().Add(time.Hour))
	connections := make(chan *websocket.Conn)
	var registrations atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/register", func(w http.ResponseWriter, r *http.Request) {
		registrations.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		_, data, err := conn.Read(ctx)
		var msg pb.Message
		if err != nil || proto.Unmarshal(data, &msg) != nil || msg.GetRegister().GetHostname() != "fixture pc" {
			t.Error("invalid registration")
			return
		}
		reply := &pb.Message{Payload: &pb.Message_RegisterResult{RegisterResult: &pb.RegisterResult{
			SourceUuid: "fixture-id", SourceToken: "fixture-token", LinkCode: "123456", LinkCodeExpiresAt: expiry,
		}}}
		data, err = proto.Marshal(reply)
		if err != nil || conn.Write(ctx, websocket.MessageBinary, data) != nil {
			t.Error("write registration")
			return
		}
		conn.Close(websocket.StatusNormalClosure, "done")
	})
	mux.HandleFunc("/ws/daemon", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("wrong token")
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		// Wait for the daemon's first message. Accept alone can race local initialization.
		if _, _, err := conn.Read(ctx); err != nil {
			t.Error(err)
			return
		}
		select {
		case connections <- conn:
		case <-ctx.Done():
			return
		}
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("SAVECRAFT_DEV", "1")
	t.Setenv("SAVECRAFT_INSTALL_URL", server.URL)
	t.Setenv("SAVECRAFT_PLUGIN_DIR", "")
	var generation string
	for _, fresh := range []bool{true, false} {
		func() {
			// Each boot must obtain the entire identity from the disposable profile.
			for _, key := range []string{envAuthToken, envUUID, envServerURL, envGeneration} {
				t.Setenv(key, "")
			}
			if err := loadEnvFileDefaults(app); err != nil {
				t.Fatal(err)
			}
			if !fresh && os.Getenv(envGeneration) != generation {
				t.Fatal("restart did not reload the saved registration ID")
			}
			cfg, err := loadConfig(server.URL, server.URL, "1.2.3")
			if err != nil {
				t.Fatal(err)
			}
			reg, created, err := autoRegister(ctx, cfg, envPath)
			if err != nil || created != fresh || registrations.Load() != 1 || cfg.Daemon.SourceUUID != "fixture-id" {
				t.Fatalf("registration mismatch %v %v", created, err)
			}
			vars, err := envfile.Read(envPath)
			if err != nil || vars["OTHER"] != "retained" || vars["SAVECRAFT_SOURCE_ID"] != "fixture pc" {
				t.Fatal("configuration was lost")
			}
			if fresh {
				generation = os.Getenv(envGeneration)
				if runtime.GOOS == "windows" && generation == "" {
					t.Fatal("missing Windows registration ID")
				}
			}
			if vars[envGeneration] != generation {
				t.Fatal("profile did not preserve the registration ID")
			}
			if runtime.GOOS != "windows" {
				for path, mode := range map[string]os.FileMode{envPath: 0600, filepath.Dir(envPath): 0700} {
					info, err := os.Stat(path)
					if err != nil || info.Mode().Perm() != mode {
						t.Errorf("insecure path %s", path)
					}
				}
			}
			api := localapi.NewServer("127.0.0.1:0", nil)
			if err := api.Start("1.2.3"); err != nil {
				t.Fatal(err)
			}
			defer api.Shutdown(ctx)
			client := localapi.NewClient("http://" + api.Addr())
			runCtx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			api.SetState(localapi.StateRegistering)
			logger := slog.New(slog.DiscardHandler)
			socket := pairingSocket{Client: newDaemonSocket(cfg, logger), check: func() {
				boot, err := client.Boot(ctx)
				if err != nil || boot.State != localapi.StateRegistering {
					t.Errorf("ready before WS startup: %+v %v", boot, err)
				}
			}}
			go func() {
				life := &updateLifecycle{binary: filepath.Join(home, "daemon"), stop: stop}
				done <- life.runDaemonSubsystems(runCtx, cfg, svcmgr.Config{}, "1.2.3", app, server.URL, api, reg, fresh, logger, "0", socket)
			}()
			defer func() {
				stop()
				select {
				case err := <-done:
					if err != nil {
						t.Error(err)
					}
				case <-ctx.Done():
					t.Error("daemon did not stop")
				}
			}()
			var conn *websocket.Conn
			select {
			case conn = <-connections:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			boot, err := client.Boot(ctx)
			if err != nil || boot.Version != "1.2.3" || boot.Linked {
				t.Fatalf("premature confirmation: %+v %v", boot, err)
			}
			link, status, err := client.Link(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if fresh {
				if boot.State != localapi.StateRegistered || status != 200 || link.LinkCode != "123456" {
					t.Fatal("cold boot lost registration code")
				}
			} else if boot.State != localapi.StateRunning || status != 503 || link.LinkCode != "" {
				t.Fatal("restart must await server confirmation")
			}
			data, err := proto.Marshal(
				&pb.Message{Payload: &pb.Message_SourceLinked{SourceLinked: &pb.SourceLinked{UserUuid: "account"}}},
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
				t.Fatal(err)
			}
			for {
				boot, err = client.Boot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if boot.Linked {
					break
				}
				time.Sleep(time.Millisecond)
			}
			link, status, err = client.Link(ctx)
			if err != nil || status != 404 || link.LinkCode != "" || link.LinkURL != "" || link.ExpiresAt != "" {
				t.Error("stale data after confirmation")
			}
			if fresh && runtime.GOOS != "windows" {
				// Simulate a permissive previous installation, then reuse the token.
				if err := os.Chmod(envPath, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Dir(envPath), 0755); err != nil {
					t.Fatal(err)
				}
			}
		}()
	}
}
