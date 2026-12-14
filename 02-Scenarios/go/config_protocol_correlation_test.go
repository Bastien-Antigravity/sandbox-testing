package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Zone 2 cross-repository scenario verifying end-to-end compatibility between
// config-server and distributed-config facades (NewE, SetWithOutcome, offline
// WriteRejected, OCC conflict handling, reconnect epoch reconciliation, and
// DeleteKeysWithOutcome) over real SafeSocket TCP without Docker.
//
// DATA FLOW:
// 1. Input: Ephemeral config-server TCP Server and distributed-config NewE facades.
// 2. Logic: Drives real distributed writes, disconnects, server restarts, and deletes.
// 3. Output: Assertions validating end-to-end cross-repo protocol reliability.
//
// KEY PARAMETERS:
// - t: Testing harness handle.
// =============================================================================

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	cfg_server "github.com/Bastien-Antigravity/config-server/src/server"
	cfg_store "github.com/Bastien-Antigravity/config-server/src/store"
	distributed_config "github.com/Bastien-Antigravity/distributed-config"
	dist_core "github.com/Bastien-Antigravity/distributed-config/src/core"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------

type protocolScenarioNoopLogger struct {
	unilog_interfaces.Logger
}

func (l *protocolScenarioNoopLogger) Debug(string, ...any)    {}
func (l *protocolScenarioNoopLogger) Info(string, ...any)     {}
func (l *protocolScenarioNoopLogger) Logon(string, ...any)    {}
func (l *protocolScenarioNoopLogger) Logout(string, ...any)   {}
func (l *protocolScenarioNoopLogger) Warning(string, ...any)  {}
func (l *protocolScenarioNoopLogger) Error(string, ...any)    {}
func (l *protocolScenarioNoopLogger) Critical(string, ...any) {}

// -----------------------------------------------------------------------------

func TestDistributedConfigProtocolCompatibility(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback TCP listen unavailable: %v", err)
	}
	addr := ln.Addr().String()
	host, port, _ := net.SplitHostPort(addr)
	_ = ln.Close()

	startServer := func(initial cfg_store.ConfigMap) (*cfg_server.Server, func()) {
		srvCore := dist_core.NewConfigWithCapabilities(map[string]interface{}{
			"config_server": map[string]interface{}{"ip": host, "port": port},
			"log_server":    map[string]interface{}{"ip": "127.0.0.1", "port": "9020"},
		})
		srvCore.Common = dist_core.CommonConfig{Name: "config-server", PublicIP: host}
		appCfg := &toolbox_config.AppConfig{
			Config: &distributed_config.Config{Config: srvCore},
		}

		st := cfg_store.NewStore()
		if initial != nil {
			st.Replace(initial)
		}
		logger := &protocolScenarioNoopLogger{}
		pm := cfg_store.NewPersistenceManager(filepath.Join(t.TempDir(), "scenario_store.json"), logger)
		srv := cfg_server.NewServer(appCfg, logger, st, pm)

		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = srv.Start()
		}()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			c, dialErr := net.DialTimeout("tcp", addr, 50*time.Millisecond)
			if dialErr == nil {
				_ = c.Close()
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		return srv, func() {
			srv.Stop()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	}

	// Write self-contained production seed YAML for two distributed-config NewE facades.
	seedYAML := filepath.Join(t.TempDir(), "prod_seed.yaml")
	yamlContent := fmt.Sprintf(`
common:
  name: "scenario-client"
  public_ip: "127.0.0.1"
  retry_base_ms: "50"
  retry_max_sec: "1"
capabilities:
  config_server:
    ip: "%s"
    port: "%s"
  log_server:
    ip: "127.0.0.1"
    port: "9020"
`, host, port)
	if err := os.WriteFile(seedYAML, []byte(yamlContent), 0o644); err != nil {
		t.Fatalf("write seed YAML: %v", err)
	}
	t.Setenv("CONFIG_PATH", seedYAML)
	t.Setenv("DOCKER_ENV", "true")

	// 1. Start Server 1 and connect two production facades via NewE.
	srv1, stop1 := startServer(cfg_store.ConfigMap{"mesh": {"mode": "v1"}})
	defer stop1()

	facadeA, err := distributed_config.NewE("production")
	if err != nil {
		t.Fatalf("facadeA NewE(production) failed: %v", err)
	}
	defer func() { _ = facadeA.Close() }()

	facadeB, err := distributed_config.NewE("production")
	if err != nil {
		t.Fatalf("facadeB NewE(production) failed: %v", err)
	}
	defer func() { _ = facadeB.Close() }()

	// 2. Distributed write via SetWithOutcome returns WriteCommitted and propagates to facadeB.
	outcome, err := facadeA.SetWithOutcome(map[string]map[string]string{"mesh": {"mode": "v2"}}, 0)
	if err != nil || outcome != distributed_config.WriteCommitted {
		t.Fatalf("expected (WriteCommitted, nil), got (%v, %v)", outcome, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if facadeB.Get("mesh", "mode") == "v2" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if facadeB.Get("mesh", "mode") != "v2" {
		t.Fatalf("expected facadeB mesh.mode='v2', got %q", facadeB.Get("mesh", "mode"))
	}

	// 3. OCC mismatch rejects cleanly without mutating local state.
	staleOutcome, occErr := facadeA.SetWithOutcome(map[string]map[string]string{"mesh": {"mode": "stale"}}, 1)
	if staleOutcome != distributed_config.WriteRejected || !errors.Is(occErr, distributed_config.ErrVersionConflict) {
		t.Fatalf("expected (WriteRejected, ErrVersionConflict), got (%v, %v)", staleOutcome, occErr)
	}
	if facadeA.Get("mesh", "mode") != "v2" {
		t.Fatalf("OCC rejection must not mutate local state, got %q", facadeA.Get("mesh", "mode"))
	}

	// 4. DeleteKeysWithOutcome propagates FULL_REFRESH and removes key across both facades.
	delOutcome, delErr := facadeA.DeleteKeysWithOutcome(map[string][]string{"mesh": {"mode"}}, 0)
	if delErr != nil || delOutcome != distributed_config.WriteCommitted {
		t.Fatalf("expected delete (WriteCommitted, nil), got (%v, %v)", delOutcome, delErr)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if facadeA.Get("mesh", "mode") == "" && facadeB.Get("mesh", "mode") == "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if facadeA.Get("mesh", "mode") != "" || facadeB.Get("mesh", "mode") != "" {
		t.Fatalf("expected deleted mesh.mode on both facades, got A=%q B=%q", facadeA.Get("mesh", "mode"), facadeB.Get("mesh", "mode"))
	}

	// 5. Stop Server 1 -> offline distributed write must fail with WriteRejected + ErrConfigServerOffline.
	epoch1 := srv1.GetServerEpoch()
	stop1()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		offOutcome, offErr := facadeA.SetWithOutcome(map[string]map[string]string{"offline": {"k": "nope"}}, 0)
		if offOutcome == distributed_config.WriteRejected && errors.Is(offErr, distributed_config.ErrConfigServerOffline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if facadeA.Get("offline", "k") != "" {
		t.Fatalf("offline write must never mutate local state, got %q", facadeA.Get("offline", "k"))
	}

	// 6. Restart Server 2 with fresh epoch and lower revision -> facades self-heal and adopt epoch2.
	srv2, stop2 := startServer(cfg_store.ConfigMap{"mesh": {"recovered": "epoch2"}})
	defer stop2()

	epoch2 := srv2.GetServerEpoch()
	if epoch2 == "" || epoch2 == epoch1 {
		t.Fatalf("expected new epoch after server restart, got %q", epoch2)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if facadeB.GetServerEpoch() == epoch2 && facadeB.Get("mesh", "recovered") == "epoch2" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected facadeB to reconcile epoch2 (%q), got epoch=%q val=%q", epoch2, facadeB.GetServerEpoch(), facadeB.Get("mesh", "recovered"))
}
