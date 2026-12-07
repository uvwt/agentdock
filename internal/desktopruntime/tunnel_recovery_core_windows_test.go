//go:build windows

package desktopruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/uvwt/agentdock/internal/fs/processlock"
)

func TestCoreRecoversNamedTunnelSupervisor(t *testing.T) {
	root, manifest, _ := recoveryTestLayout(t)
	manifest.Port = 8765
	manifest.TunnelMode = "named"
	manifest.LocalMCPURL = "http://127.0.0.1:8765/mcp"
	manifest.PublicURL = "https://example.test"
	manifest.SchemaVersion = SchemaVersion
	if err := Save(filepath.Join(root, "runtime.json"), manifest); err != nil {
		t.Fatal(err)
	}
	if err := platformSetTunnelAutostart(t.Context(), root, true); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Second)
	if err := writeTunnelHealth(root, tunnelHealthSnapshot{State: "waiting_network"}); err != nil {
		t.Fatal(err)
	}
	if namedTunnelSupervisorStalled(root, uint32(os.Getpid()), now, now.Add(-time.Hour)) {
		t.Fatal("a heartbeat written after the check began was treated as stalled")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	launches := 0
	launch := func(context.Context, tunnelRuntime) error { launches++; return nil }
	recover := func(pid uint32, observed time.Time) {
		t.Helper()
		watch := namedTunnelCoreWatch{
			launch: launch,
			owner:  func(tunnelRuntime) (uint32, error) { return pid, nil },
			terminate: func(_ context.Context, _ tunnelRuntime, got uint32) error {
				if got != pid {
					t.Fatalf("terminated PID %d, want %d", got, pid)
				}
				pid = 0
				return nil
			},
		}
		if pid != 0 {
			if err := os.WriteFile(filepath.Join(root, tunnelHealthFile), []byte(`{"supervisor_pid":17,"observed_at":"`+observed.UTC().Format(time.RFC3339Nano)+`","state":"waiting_network"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := watch.check(ctx, root, time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	recover(17, time.Now())
	if launches != 0 {
		t.Fatal("a responsive supervisor waiting for network was restarted")
	}
	recover(0, time.Time{})
	if launches != 1 {
		t.Fatal("the missing supervisor was not restarted")
	}
	recover(17, time.Now().Add(-2*time.Minute))
	if launches != 2 {
		t.Fatal("the stalled supervisor was not replaced")
	}
	lease, err := processlock.Acquire(ctx, filepath.Join(root, "install", "transaction.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	recover(0, time.Time{})
	if launches != 2 {
		t.Fatal("the supervisor was restarted during installation")
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := QuiesceWindowsTunnel(ctx, root); err != nil {
		t.Fatal(err)
	}
	recover(0, time.Time{})
	if launches != 3 {
		t.Fatal("temporarily stopping the supervisor for an update cleared its run intent")
	}
	if err := platformTunnelAction(ctx, root, "stop"); err != nil {
		t.Fatal(err)
	}
	recover(0, time.Time{})
	if launches != 3 {
		t.Fatal("the deliberately stopped supervisor was restarted")
	}
}
