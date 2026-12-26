package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Zone-2 cross-repository drop-in logger replacement scenarios validating that
// flexible-logger, universal-logger, microservice-toolbox, and safe-socket
// loggers plug directly into distributed-config with zero adapters, propagate
// through to underlying safe-socket transports, preserve caller-owned logger
// lifecycles, and avoid recursive feedback loops when a network logger sink
// configured via distributed-config streams Cap'n Proto logs over safe-socket.
//
// DATA FLOW:
// 1. Input: Real ecosystem loggers injected via NewEWithLogger and SetLogger
//    against in-process mock config-server and Cap'n Proto log-server endpoints.
// 2. Logic: Exercises compile-time interface compatibility, dynamic runtime
//    logger swapping, OCC writes, BROADCAST_SYNC live updates, and 100 hot-path
//    reads while flexible-logger ships logs over safe-socket.
// 3. Output: Zero-skip deterministic cross-repository assertions under -race.
//
// KEY PARAMETERS:
// - t: Standard Go testing handle.
// =============================================================================

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	distributed_config "github.com/Bastien-Antigravity/distributed-config"
	distconf_pb "github.com/Bastien-Antigravity/distributed-config/src/schemas"
	flex_factory "github.com/Bastien-Antigravity/flexible-logger/src/factory"
	flex_interfaces "github.com/Bastien-Antigravity/flexible-logger/src/interfaces"
	flex_models "github.com/Bastien-Antigravity/flexible-logger/src/models"
	flex_serializers "github.com/Bastien-Antigravity/flexible-logger/src/serializers"
	flex_sink "github.com/Bastien-Antigravity/flexible-logger/src/sink"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/conn_manager"
	toolbox_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/logger"
	capnp_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/schemas/logger"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
	unilog_logger "github.com/Bastien-Antigravity/universal-logger/src/logger"

	capnp "capnproto.org/go/capnp/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// -----------------------------------------------------------------------------

// Compile-time proof that all four ecosystem logger interfaces satisfy
// distributed_config.Logger directly with zero wrapper adapters and no Close() coupling.
var (
	_ distributed_config.Logger = (flex_interfaces.Logger)(nil)
	_ distributed_config.Logger = (unilog_interfaces.Logger)(nil)
	_ distributed_config.Logger = (toolbox_logger.Logger)(nil)
	_ distributed_config.Logger = (safesocket.Logger)(nil)
)

// -----------------------------------------------------------------------------

type mockFramedConn interface {
	ReadMessage() ([]byte, error)
	Write([]byte) (int, error)
	Close() error
}

type mockConfigServer struct {
	srv     safesocket.ServerSocket
	addr    string
	epoch   string
	mu      sync.Mutex
	version uint64
	data    map[string]map[string]string
	conns   map[mockFramedConn]struct{}
}

func startMockConfigServer(t *testing.T, initial map[string]map[string]string) *mockConfigServer {
	t.Helper()
	srv, err := safesocket.CreateServerWithConfig("auto-hello:mock-config-server", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
	}, true)
	require.NoError(t, err)

	addr, err := srv.GetAddr()
	require.NoError(t, err)

	cloned := make(map[string]map[string]string, len(initial))
	for sec, kv := range initial {
		inner := make(map[string]string, len(kv))
		for k, v := range kv {
			inner[k] = v
		}
		cloned[sec] = inner
	}

	m := &mockConfigServer{
		srv:     srv,
		addr:    addr,
		epoch:   "dropin-epoch-1",
		version: 1,
		data:    cloned,
		conns:   make(map[mockFramedConn]struct{}),
	}

	go func() {
		for {
			conn, aErr := srv.Accept()
			if aErr != nil {
				return
			}
			m.mu.Lock()
			m.conns[conn] = struct{}{}
			m.mu.Unlock()
			go m.handleConn(conn)
		}
	}()

	t.Cleanup(func() {
		_ = srv.Close()
		m.mu.Lock()
		for c := range m.conns {
			_ = c.Close()
		}
		m.mu.Unlock()
	})

	return m
}

func (m *mockConfigServer) handleConn(conn mockFramedConn) {
	defer func() {
		m.mu.Lock()
		delete(m.conns, conn)
		m.mu.Unlock()
		_ = conn.Close()
	}()

	for {
		raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var req distconf_pb.ConfigMsg
		if err := proto.Unmarshal(raw, &req); err != nil {
			continue
		}

		switch req.Command {
		case distconf_pb.ConfigMsg_GET_SYNC, distconf_pb.ConfigMsg_FULL_REFRESH:
			m.mu.Lock()
			payload, _ := json.Marshal(m.data)
			ver := m.version
			m.mu.Unlock()

			resp := &distconf_pb.ConfigMsg{
				Command:     req.Command,
				Payload:     payload,
				Version:     ver,
				RequestId:   req.RequestId,
				ServerEpoch: m.epoch,
			}
			if wire, mErr := proto.Marshal(resp); mErr == nil {
				_, _ = conn.Write(wire)
			}

		case distconf_pb.ConfigMsg_PUT_SYNC:
			var updates map[string]map[string]string
			if uErr := json.Unmarshal(req.Payload, &updates); uErr != nil {
				continue
			}

			m.mu.Lock()
			if req.Version > 0 && req.Version != m.version {
				curVer := m.version
				m.mu.Unlock()
				errResp := &distconf_pb.ConfigMsg{
					Command:     distconf_pb.ConfigMsg_ERROR,
					Payload:     []byte(fmt.Sprintf("version mismatch: expected %d got %d", curVer, req.Version)),
					Version:     curVer,
					RequestId:   req.RequestId,
					ServerEpoch: m.epoch,
				}
				if wire, mErr := proto.Marshal(errResp); mErr == nil {
					_, _ = conn.Write(wire)
				}
				continue
			}

			for sec, kv := range updates {
				if m.data[sec] == nil {
					m.data[sec] = make(map[string]string, len(kv))
				}
				for k, v := range kv {
					m.data[sec][k] = v
				}
			}
			m.version++
			newVer := m.version
			targets := make([]mockFramedConn, 0, len(m.conns))
			for c := range m.conns {
				targets = append(targets, c)
			}
			m.mu.Unlock()

			ack := &distconf_pb.ConfigMsg{
				Command:     distconf_pb.ConfigMsg_ACK,
				Version:     newVer,
				RequestId:   req.RequestId,
				ServerEpoch: m.epoch,
			}
			if wire, mErr := proto.Marshal(ack); mErr == nil {
				_, _ = conn.Write(wire)
			}

			broadcast := &distconf_pb.ConfigMsg{
				Command:     distconf_pb.ConfigMsg_BROADCAST_SYNC,
				Payload:     req.Payload,
				Version:     newVer,
				ServerEpoch: m.epoch,
			}
			if wire, mErr := proto.Marshal(broadcast); mErr == nil {
				for _, c := range targets {
					_, _ = c.Write(wire)
				}
			}
		}
	}
}

func (m *mockConfigServer) pushBroadcast(t *testing.T, updates map[string]map[string]string) {
	t.Helper()
	payload, err := json.Marshal(updates)
	require.NoError(t, err)

	m.mu.Lock()
	for sec, kv := range updates {
		if m.data[sec] == nil {
			m.data[sec] = make(map[string]string, len(kv))
		}
		for k, v := range kv {
			m.data[sec][k] = v
		}
	}
	m.version++
	newVer := m.version
	targets := make([]mockFramedConn, 0, len(m.conns))
	for c := range m.conns {
		targets = append(targets, c)
	}
	m.mu.Unlock()

	broadcast := &distconf_pb.ConfigMsg{
		Command:     distconf_pb.ConfigMsg_BROADCAST_SYNC,
		Payload:     payload,
		Version:     newVer,
		ServerEpoch: m.epoch,
	}
	wire, err := proto.Marshal(broadcast)
	require.NoError(t, err)
	for _, c := range targets {
		_, _ = c.Write(wire)
	}
}

// -----------------------------------------------------------------------------

func TestDistributedConfigLoggerDropIn_MultiLoggerAndLifecycleIsolation(t *testing.T) {
	mockCS := startMockConfigServer(t, map[string]map[string]string{
		"shared": {"mode": "initial"},
	})
	csHost, csPort, err := net.SplitHostPort(mockCS.addr)
	require.NoError(t, err)

	yamlPath := filepath.Join(t.TempDir(), "test.yaml")
	yamlBody := fmt.Sprintf(`common:
  name: dropin-distconf-svc
capabilities:
  config_server:
    ip: "%s"
    port: "%s"
  log_server:
    ip: "127.0.0.1"
    port: "19020"
shared:
  mode: "local-seed"
`, csHost, csPort)
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlBody), 0600))
	t.Setenv("CONFIG_PATH", yamlPath)

	// 1. Real flexible-logger LogEngine writing to an in-memory buffer
	flexBuf := &syncBuffer{}
	flexSink := flex_sink.NewWriterSink(flexBuf, flex_serializers.NewTextSerializer())
	flexLog := flex_factory.CreateLogEngine("distconf-dropin-flex", flex_models.LevelDebug, flexSink, false, 1.0)
	defer flexLog.Close()

	// 2. Real universal-logger UniLog wrapping a second flexible-logger engine
	uniBuf := &syncBuffer{}
	uniSink := flex_sink.NewWriterSink(uniBuf, flex_serializers.NewTextSerializer())
	uniBase := flex_factory.CreateLogEngine("distconf-dropin-unilog", flex_models.LevelDebug, uniSink, false, 1.0)
	uniLog := unilog_logger.NewUniLog(uniBase)
	uniLog.AddMetadata("component", "distconf-dropin")
	defer uniLog.Close()

	// 3. Boot distributed-config with flexible-logger active from cold startup
	cfg, err := distributed_config.NewEWithLogger("test", flexLog)
	require.NoError(t, err)
	require.Equal(t, "initial", cfg.Get("shared", "mode"))

	// 4. Hot-swap to toolbox/safe-socket/universal-logger via SetLogger
	cfg.SetLogger(toolbox_logger.EnsureSafeLogger(nil))
	cfg.SetLogger(safesocket.EnsureSafeLogger(nil))
	cfg.SetLogger(uniLog)

	outcome, err := cfg.SetWithOutcome(map[string]map[string]string{
		"shared": {"mode": "updated"},
	}, cfg.GetVersion())
	require.NoError(t, err)
	require.Equal(t, distributed_config.WriteCommitted, outcome)
	require.Equal(t, "updated", cfg.Get("shared", "mode"))

	// 5. Close distributed-config and verify neither caller-owned logger was closed
	require.NoError(t, cfg.Close())

	flexLog.Info("post-distconf-close-flex-alive")
	uniLog.Info("post-distconf-close-unilog-alive")

	flexOut := flexBuf.String()
	require.Contains(t, flexOut, "Initializing Config with Profile: test")
	require.Contains(t, flexOut, "Connected to config-server")
	require.Contains(t, flexOut, "connected to")
	require.Contains(t, flexOut, "post-distconf-close-flex-alive")

	uniOut := uniBuf.String()
	require.Contains(t, uniOut, "Pushing authoritative update request")
	require.Contains(t, uniOut, "disconnected from")
	require.Contains(t, uniOut, "post-distconf-close-unilog-alive")
}

// -----------------------------------------------------------------------------

func TestDistributedConfigLoggerDropIn_CrossDependencyAndNetworkSinkAntiRecursion(t *testing.T) {
	// 1. Start in-process Cap'n Proto log-ingestion server on safe-socket
	logSrv, err := safesocket.CreateServerWithConfig("auto-hello:mock-log-server", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
	}, true)
	require.NoError(t, err)
	defer func() { _ = logSrv.Close() }()

	logAddr, err := logSrv.GetAddr()
	require.NoError(t, err)
	logHost, logPort, err := net.SplitHostPort(logAddr)
	require.NoError(t, err)

	var (
		receivedMu   sync.Mutex
		receivedLogs []string
		totalFrames  atomic.Int64
	)

	go func() {
		for {
			conn, aErr := logSrv.Accept()
			if aErr != nil {
				return
			}
			go func(c mockFramedConn) {
				defer func() { _ = c.Close() }()
				for {
					raw, rErr := c.ReadMessage()
					if rErr != nil {
						return
					}
					totalFrames.Add(1)
					msg, uErr := capnp.UnmarshalPacked(raw)
					if uErr != nil {
						continue
					}
					rec, rErr := capnp_logger.ReadRootLoggerMsg(msg)
					if rErr != nil {
						continue
					}
					text, _ := rec.Message_()
					lvl := rec.Level().String()
					receivedMu.Lock()
					receivedLogs = append(receivedLogs, fmt.Sprintf("%s:%s", lvl, text))
					receivedMu.Unlock()
				}
			}(conn)
		}
	}()

	// 2. Start in-process mock config-server advertising log_server and shared settings
	mockCS := startMockConfigServer(t, map[string]map[string]string{
		"log_server": {"ip": logHost, "port": logPort},
		"shared":     {"feature": "v1"},
	})
	csHost, csPort, err := net.SplitHostPort(mockCS.addr)
	require.NoError(t, err)

	yamlPath := filepath.Join(t.TempDir(), "test.yaml")
	yamlBody := fmt.Sprintf(`common:
  name: distconf-net-sink-app
capabilities:
  config_server:
    ip: "%s"
    port: "%s"
  log_server:
    ip: "%s"
    port: "%s"
`, csHost, csPort, logHost, logPort)
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlBody), 0600))
	t.Setenv("CONFIG_PATH", yamlPath)

	// 3. Boot distributed-config first (mirroring BootstrapService cold-path order)
	cfg, err := distributed_config.NewE("test")
	require.NoError(t, err)

	// 4. Resolve log_server from distributed-config and wire flexible-logger async Cap'n Proto sink
	resolvedLogAddr, err := cfg.GetAddress("log_server")
	require.NoError(t, err)
	require.Equal(t, logAddr, resolvedLogAddr)
	resolvedHost, resolvedPort, err := net.SplitHostPort(resolvedLogAddr)
	require.NoError(t, err)

	nm := conn_manager.NewPerformanceStrategy(nil)
	logConn := nm.Connect(&resolvedHost, &resolvedPort, nil, "auto-hello:distconf-logger-sink", conn_manager.ModeBlocking)
	require.NotNil(t, logConn)

	netWriterSink := flex_sink.NewWriterSink(logConn, flex_serializers.NewCapnpSerializer())
	asyncSink := flex_sink.NewAsyncSink(netWriterSink, 1024)
	appFlexLogger := flex_factory.CreateLogEngine("distconf-app", flex_models.LevelDebug, asyncSink, false, 1.0)

	// 5. Inject network-backed flexible-logger into live distributed-config (propagates to safe-socket)
	cfg.SetLogger(appFlexLogger)

	liveUpdateCh := make(chan string, 4)
	cfg.OnLiveConfUpdate(func(updates map[string]map[string]string) {
		if sec, ok := updates["shared"]; ok {
			if val, exists := sec["remote_flag"]; exists {
				select {
				case liveUpdateCh <- val:
				default:
				}
			}
		}
	})

	// 6. Execute authoritative OCC write, remote BROADCAST_SYNC, and 100 hot-path reads
	outcome, err := cfg.SetWithOutcome(map[string]map[string]string{
		"shared": {"feature": "v2"},
	}, cfg.GetVersion())
	require.NoError(t, err)
	require.Equal(t, distributed_config.WriteCommitted, outcome)

	mockCS.pushBroadcast(t, map[string]map[string]string{
		"shared": {"remote_flag": "enabled"},
	})

	select {
	case gotFlag := <-liveUpdateCh:
		require.Equal(t, "enabled", gotFlag)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for BROADCAST_SYNC live callback")
	}

	for i := 0; i < 100; i++ {
		require.Equal(t, "v2", cfg.Get("shared", "feature"))
		require.Equal(t, "enabled", cfg.Get("shared", "remote_flag"))
		gotAddr, aErr := cfg.GetAddress("log_server")
		require.NoError(t, aErr)
		require.Equal(t, logAddr, gotAddr)
		require.GreaterOrEqual(t, cfg.GetVersion(), uint64(3))
	}

	// 7. Close distributed-config, flush flexible-logger, and assert Cap'n Proto frames + anti-recursion
	require.NoError(t, cfg.Close())
	appFlexLogger.Info("distconf-final-sentinel")
	appFlexLogger.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		receivedMu.Lock()
		joined := strings.Join(receivedLogs, "\n")
		receivedMu.Unlock()
		if strings.Contains(joined, "distconf-final-sentinel") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	receivedMu.Lock()
	snapshot := append([]string(nil), receivedLogs...)
	receivedMu.Unlock()
	joined := strings.Join(snapshot, "\n")

	require.Contains(t, joined, "Pushing authoritative update request")
	require.Contains(t, joined, "disconnected from")
	require.Contains(t, joined, "distconf-final-sentinel")

	gotFrames := totalFrames.Load()
	require.Less(t, gotFrames, int64(40), "unexpected log amplification (%d frames) — possible hot-path logging recursion", gotFrames)
}
