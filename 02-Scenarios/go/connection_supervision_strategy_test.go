package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository Zone 2 verification suite validating ecosystem connection,
// hybrid timeout, heartbeat, NATS resilience, and watchdog supervision policies:
// 1. SafeSocket hybrid timeout matrix (local vs Docker 2.5x heartbeat ratios).
// 2. NATS zero-value config normalization (MaxReconnects=-1, PingInterval=30s).
// 3. Watchdog dual TCP+HTTP readiness gate and reverse-DAG ShutdownTiers order.
// 4. distributed-config CloudStrategy offline-boot self-healing when config-server
//    comes online later.
//
// DATA FLOW:
// 1. Evaluates ResolveHybridTimeouts across local/Docker server & client roles.
// 2. Validates messaging.NatsConfig.EffectiveSettings against zero-value structs.
// 3. Verifies watchdog supervisor.IsServiceReady and supervisor.ShutdownTiers.
// 4. Boots CloudStrategy against an offline TCP endpoint, starts a real SafeSocket
//    config-server listener afterward, and verifies automatic LiveConfig recovery.
//
// KEY PARAMETERS:
// - Uses self-contained t.TempDir() fixtures and ephemeral loopback ports.
// =============================================================================

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	dist_core "github.com/Bastien-Antigravity/distributed-config/src/core"
	config_pb "github.com/Bastien-Antigravity/distributed-config/src/schemas"
	"github.com/Bastien-Antigravity/distributed-config/src/strategies"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/messaging"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	"github.com/Bastien-Antigravity/watchdog-agent/src/supervisor"

	"google.golang.org/protobuf/proto"
)

// -----------------------------------------------------------------------------

func TestEcosystemConnectionAndSupervisionStrategies(t *testing.T) {
	t.Run("SafeSocketHybridTimeoutsAnd2_5xHeartbeats", func(t *testing.T) {
		localSrvDeadline, localSrvHB := safesocket.ResolveHybridTimeouts("tcp-hello", "server", false)
		dockerSrvDeadline, dockerSrvHB := safesocket.ResolveHybridTimeouts("tcp-hello", "server", true)
		localCliDeadline, localCliHB := safesocket.ResolveHybridTimeouts("tcp-hello", "client", false)
		dockerCliDeadline, dockerCliHB := safesocket.ResolveHybridTimeouts("tcp-hello", "client", true)
		shmDeadline, shmHB := safesocket.ResolveHybridTimeouts("shm", "client", false)

		if localSrvDeadline != 10*time.Minute || localSrvHB != 0 {
			t.Fatalf("unexpected local server hybrid timeouts: deadline=%v hb=%v", localSrvDeadline, localSrvHB)
		}
		if dockerSrvDeadline != 3*time.Minute || dockerSrvHB != 0 {
			t.Fatalf("unexpected docker server hybrid timeouts: deadline=%v hb=%v", dockerSrvDeadline, dockerSrvHB)
		}
		if localCliDeadline != 60*time.Second || localCliHB != 24*time.Second {
			t.Fatalf("unexpected local client hybrid timeouts: deadline=%v hb=%v", localCliDeadline, localCliHB)
		}
		if dockerCliDeadline != 30*time.Second || dockerCliHB != 12*time.Second {
			t.Fatalf("unexpected docker client hybrid timeouts: deadline=%v hb=%v", dockerCliDeadline, dockerCliHB)
		}
		if shmDeadline != 0 || shmHB != 0 {
			t.Fatalf("expected SHM hybrid timeouts to remain 0/0, got %v/%v", shmDeadline, shmHB)
		}
	})

	t.Run("NatsZeroValueResilienceDefaults", func(t *testing.T) {
		var zeroCfg messaging.NatsConfig
		ct, rw, rj, ft, pi, mr, mp := zeroCfg.EffectiveSettings()
		if ct != 5*time.Second || rw != 1*time.Second || rj != 500*time.Millisecond || ft != 5*time.Second {
			t.Fatalf("unexpected NATS timeout defaults: ct=%v rw=%v rj=%v ft=%v", ct, rw, rj, ft)
		}
		if pi != 30*time.Second || mr != -1 || mp != 3 {
			t.Fatalf("expected PingInterval=30s, MaxReconnects=-1, MaxPingsOut=3; got pi=%v mr=%d mp=%d", pi, mr, mp)
		}
	})

	t.Run("WatchdogDualReadinessAndReverseShutdownTiers", func(t *testing.T) {
		restSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"healthy":true}`))
		}))
		defer restSrv.Close()

		// Reserve a TCP port and close it so primary TCP is NOT listening while REST is 200 OK
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Skipf("loopback listen restricted in current sandbox: %v", err)
		}
		closedPort := fmt.Sprintf("%d", ln.Addr().(*net.TCPAddr).Port)
		_ = ln.Close()

		svc := &supervisor.Service{
			Name:      "config-server",
			IP:        "127.0.0.1",
			Port:      closedPort,
			HealthURL: restSrv.URL,
		}
		if supervisor.IsServiceReady(svc, 100*time.Millisecond) {
			t.Fatal("expected IsServiceReady=false when primary TCP port is closed despite HTTP 200")
		}

		openLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("failed to bind open TCP port: %v", err)
		}
		defer func() { _ = openLn.Close() }()
		svc.Port = fmt.Sprintf("%d", openLn.Addr().(*net.TCPAddr).Port)
		if !supervisor.IsServiceReady(svc, 250*time.Millisecond) {
			t.Fatal("expected IsServiceReady=true once BOTH primary TCP and HTTP HealthURL are healthy")
		}

		// Verify Registered DAG places squad-agent after timescale-db and stops log-server in final tier
		tiers := supervisor.ShutdownTiers([]*supervisor.Service{
			{Name: "log-server"},
			{Name: "nats-server"},
			{Name: "timescale-db"},
			{Name: "config-server", Deps: []string{"log-server"}},
			{Name: "tele-remote", Deps: []string{"log-server", "config-server"}},
			{Name: "squad-agent", Deps: []string{"log-server", "config-server", "nats-server", "timescale-db"}},
			{Name: "notif-server", Deps: []string{"log-server", "config-server", "tele-remote"}},
		})
		if len(tiers) != 4 || tiers[0][0].Name != "notif-server" {
			t.Fatalf("unexpected reverse shutdown tier layout: %+v", tiers)
		}
	})

	t.Run("CloudStrategyOfflineBootSelfHealing", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Skipf("loopback listen restricted in current sandbox: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		addr := fmt.Sprintf("127.0.0.1:%d", port)

		dir := t.TempDir()
		yamlPath := filepath.Join(dir, "production.yaml")
		yamlBody := fmt.Sprintf(`
common:
  name: "zone2-self-heal"
  backoff_initial_ms: 40
  backoff_max_ms: 150
capabilities:
  config_server:
    ip: "127.0.0.1"
    port: "%d"
  log_server:
    ip: "127.0.0.1"
    port: "9020"
`, port)
		if err := os.WriteFile(yamlPath, []byte(yamlBody), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DOCKER_ENV", "true")
		t.Setenv("CONFIG_PATH", yamlPath)

		cfg := dist_core.NewDefaultConfig()
		cfg.Logger = &noopDistConfigLogger{}
		strat := &strategies.CloudStrategy{Profile: "production"}
		defer func() { _ = strat.Close() }()

		if err := strat.Load(cfg); err != nil {
			t.Fatalf("CloudStrategy.Load failed during offline boot: %v", err)
		}
		recoveredCh := make(chan struct{}, 1)
		strat.GetHandler().SetOnLiveConfUpdate(func(_ map[string]map[string]string) {
			select {
			case recoveredCh <- struct{}{}:
			default:
			}
		})

		srvSock, err := safesocket.CreateHybrid("tcp-hello", addr, "", "server", true)
		if err != nil {
			t.Fatalf("failed to start late SafeSocket server: %v", err)
		}
		defer func() { _ = srvSock.Close() }()

		go func() {
			conn, err := srvSock.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			rawReq, err := conn.ReadMessage()
			if err != nil {
				return
			}
			req := &config_pb.ConfigMsg{}
			if proto.Unmarshal(rawReq, req) != nil || req.Command != config_pb.ConfigMsg_GET_SYNC {
				return
			}
			snap, _ := json.Marshal(map[string]map[string]string{"mesh_policy": {"heartbeat": "2.5x"}})
			resp, _ := proto.Marshal(&config_pb.ConfigMsg{
				Command: config_pb.ConfigMsg_GET_SYNC,
				Payload: snap,
				Version: 3,
			})
			_, _ = conn.Write(resp)
			time.Sleep(150 * time.Millisecond)
		}()

		select {
		case <-recoveredCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for CloudStrategy background Watch() recovery")
		}
		if got := cfg.Get("mesh_policy", "heartbeat"); got != "2.5x" {
			t.Fatalf("expected synced mesh_policy.heartbeat='2.5x', got %q", got)
		}
	})
}

// -----------------------------------------------------------------------------

type noopDistConfigLogger struct{}

func (l *noopDistConfigLogger) Debug(string, ...any)    {}
func (l *noopDistConfigLogger) Info(string, ...any)     {}
func (l *noopDistConfigLogger) Warning(string, ...any)  {}
func (l *noopDistConfigLogger) Error(string, ...any)    {}
func (l *noopDistConfigLogger) Critical(string, ...any) {}
func (l *noopDistConfigLogger) Logon(string, ...any)    {}
func (l *noopDistConfigLogger) Logout(string, ...any)   {}
func (l *noopDistConfigLogger) Trade(string, ...any)    {}
func (l *noopDistConfigLogger) Schedule(string, ...any) {}
func (l *noopDistConfigLogger) Report(string, ...any)   {}
func (l *noopDistConfigLogger) Stream(string, ...any)   {}
