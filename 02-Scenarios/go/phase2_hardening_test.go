package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository Phase 2 hardening scenarios verifying:
// 1. SafeSocket fails closed with safesocket.ErrFrameTooLarge on oversized frames.
// 2. NetworkManager & ManagedConnection (MaxRetries=-1, Jitter=0.2) fail fast on
//    disconnected Write(), execute background retries with 3-strike capability
//    resolution, and deliver payloads once recovered.
// 3. Watchdog supervisor transitions crash-looping daemons to half-open recovery
//    probes while preserving manual PauseService isolation.
//
// DATA FLOW:
// 1. Subtest 1 writes a MaxPayloadSize+1 length header over net.Pipe and verifies closure.
// 2. Subtest 2 binds AppConfig + NetworkManager + Dialer, asserts fast-fail Write, and
//    verifies automatic endpoint failover recovery.
// 3. Subtest 3 supervises an ephemeral shell daemon through CrashLoop -> HalfOpen -> Pause.
//
// KEY PARAMETERS:
// - secretless/sandbox-safe: Uses net.Pipe, Dialer hooks, and temp shell scripts.
// =============================================================================

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	distributed_config "github.com/Bastien-Antigravity/distributed-config"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/conn_manager"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	"github.com/Bastien-Antigravity/safe-socket/src/transports"
	watchdog_server "github.com/Bastien-Antigravity/watchdog-agent/src/server"
	"github.com/Bastien-Antigravity/watchdog-agent/src/supervisor"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

type phase2RecordingConn struct {
	mu     sync.Mutex
	writes []string
	closed atomic.Bool
}

func (c *phase2RecordingConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, string(p))
	return len(p), nil
}

func (c *phase2RecordingConn) Close() error {
	c.closed.Store(true)
	return nil
}

// -----------------------------------------------------------------------------

func TestPhase2Hardening(t *testing.T) {
	t.Run("SafeSocketOversizedFrameClosesStreamWithTypedError", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		defer func() { _ = serverConn.Close() }()
		defer func() { _ = clientConn.Close() }()

		sock := transports.NewFramedTCPSocket(serverConn, 0)

		go func() {
			var header [4]byte
			binary.BigEndian.PutUint32(header[:], transports.MaxPayloadSize+1)
			_, _ = clientConn.Write(header[:])
		}()

		_, err := sock.ReadMessage()
		require.Error(t, err)
		require.ErrorIs(t, err, safesocket.ErrFrameTooLarge)

		_, followUpErr := sock.ReadMessage()
		require.Error(t, followUpErr, "stream must stay closed after oversized frame")
	})

	t.Run("ConnManagerNonBlockingWriteRecoveryAnd3StrikeSync", func(t *testing.T) {
		tmpCfg := filepath.Join(t.TempDir(), "phase2_cm.yaml")
		require.NoError(t, os.WriteFile(tmpCfg, []byte("common:\n  name: phase2-cm\n"), 0o600))
		t.Setenv("CONFIG_PATH", tmpCfg)

		dConf := distributed_config.New("standalone")
		dConf.Capabilities = map[string]interface{}{
			"phase2_svc": map[string]interface{}{
				"ip":   "127.0.0.1",
				"port": "9101",
			},
		}
		ac := &config.AppConfig{
			Profile: "standalone",
			Config:  dConf,
		}

		nm := conn_manager.NewNetworkManager(ac, nil)
		require.InDelta(t, 0.2, nm.Jitter, 1e-9)
		nm.BaseDelay = 10 * time.Millisecond
		nm.MaxDelay = 30 * time.Millisecond
		nm.Jitter = 0.0

		recoveredConn := &phase2RecordingConn{}
		var migrated atomic.Bool

		nm.OnError = func(attempt int, err error, source string, msg string) {
			// On 3rd failed attempt, update LiveConfig to migrated standby port 9102
			if attempt == 3 {
				_ = dConf.Set(map[string]map[string]string{
					"phase2_svc": {
						"ip":   "127.0.0.1",
						"port": "9102",
					},
				})
				migrated.Store(true)
			}
		}

		nm.Dialer = func(ep *conn_manager.Endpoint) (io.WriteCloser, error) {
			if ep.Port == "9102" && migrated.Load() {
				return recoveredConn, nil
			}
			return nil, errors.New("primary endpoint unavailable")
		}

		ep, err := ac.GetListenAddr("phase2_svc")
		require.NoError(t, err)
		host, port, err := net.SplitHostPort(ep)
		require.NoError(t, err)

		mc := conn_manager.NewManagedConnection(nm, conn_manager.NewEndpoint(host, port, "", "tcp"))
		_ = mc // Ensure ManagedConnection bound to capability via ConnectCapability below
		mcCap, err := nm.ConnectCapability("phase2_svc", conn_manager.ModeNonBlocking)
		require.NoError(t, err)
		defer func() { _ = mcCap.Close() }()

		// Calling Write while offline with MaxRetries=-1 must fail fast without blocking
		start := time.Now()
		_, wErr := mcCap.Write([]byte("early-frame"))
		elapsed := time.Since(start)
		require.Error(t, wErr)
		require.Less(t, elapsed, 100*time.Millisecond)

		// Wait for 3-strike failover to 9102 and background reconnection
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_, curPort := mcCap.GetEndpoint()
			if curPort == "9102" {
				if n, okErr := mcCap.Write([]byte("recovered-frame")); okErr == nil && n == len("recovered-frame") {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}

		_, finalPort := mcCap.GetEndpoint()
		require.Equal(t, "9102", finalPort)
		recoveredConn.mu.Lock()
		defer recoveredConn.mu.Unlock()
		require.Contains(t, recoveredConn.writes, "recovered-frame")
	})

	t.Run("WatchdogSupervisorHalfOpenSelfHealing", func(t *testing.T) {
		oldServices := supervisor.Services
		t.Cleanup(func() {
			supervisor.Services = oldServices
		})

		tmpDir := t.TempDir()
		healFlag := filepath.Join(tmpDir, "heal.flag")
		aliveFlag := filepath.Join(tmpDir, "alive.flag")
		scriptPath := filepath.Join(tmpDir, "daemon.sh")

		script := "#!/bin/sh\n" +
			"if [ -f \"" + healFlag + "\" ]; then\n" +
			"  touch \"" + aliveFlag + "\"\n" +
			"  sleep 10\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n"
		require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o755))

		svc := &supervisor.Service{
			Name:         "phase2-halfopen-daemon",
			CapName:      "phase2_halfopen_daemon",
			Path:         tmpDir,
			RunCmd:       "/bin/sh",
			RunArgs:      []string{scriptPath},
			MaxCrashes:   2,
			CrashWindow:  2 * time.Second,
			RestartDelay: 20 * time.Millisecond,
			MaxBackoff:   120 * time.Millisecond,
		}
		supervisor.Services = []*supervisor.Service{svc}
		ctrl := watchdog_server.NewController("", "")
		ctx := context.Background()

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			supervisor.MonitorAndSupervise(svc, os.Environ(), nil)
		}()

		defer func() {
			_ = ctrl.PauseService(ctx, svc.Name)
			supervisor.KillAll()
			wg.Wait()
		}()

		// 1. Confirm circuit breaker trips to CrashLoop (Paused=true, InCrashLoop=true)
		require.Eventually(t, func() bool {
			status, stErr := ctrl.GetStatus(ctx)
			if stErr != nil || len(status.Services) == 0 {
				return false
			}
			for _, s := range status.Services {
				if s.Name == svc.Name {
					return s.InCrashLoop && s.Paused
				}
			}
			return false
		}, 3*time.Second, 20*time.Millisecond)

		// 2. Heal underlying issue and confirm automatic half-open recovery
		require.NoError(t, os.WriteFile(healFlag, []byte("ok"), 0o644))
		require.Eventually(t, func() bool {
			if _, statErr := os.Stat(aliveFlag); statErr != nil {
				return false
			}
			status, stErr := ctrl.GetStatus(ctx)
			if stErr != nil {
				return false
			}
			for _, s := range status.Services {
				if s.Name == svc.Name {
					return s.Running && !s.Paused
				}
			}
			return false
		}, 3*time.Second, 20*time.Millisecond)

		// 3. Confirm manual PauseService isolates service from half-open probes
		require.NoError(t, ctrl.PauseService(ctx, svc.Name))
		time.Sleep(250 * time.Millisecond)
		status, err := ctrl.GetStatus(ctx)
		require.NoError(t, err)
		for _, s := range status.Services {
			if s.Name == svc.Name {
				require.True(t, s.Paused)
				require.False(t, s.Running)
				require.False(t, s.InCrashLoop)
			}
		}
	})
}
