package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Zone-2 cross-repository drop-in logger replacement scenarios validating that
// flexible-logger, universal-logger, safe-socket, and distributed-config loggers
// plug directly into every microservice-toolbox module with zero adapters,
// populate accurate automatic caller metadata (Filename, LineNumber, FunctionName),
// preserve caller-owned logger lifecycles across module shutdowns, and exhibit
// zero recursive feedback loops when a flexible-logger Cap'n Proto network sink
// streams over conn_manager / safe-socket itself.
//
// DATA FLOW:
// 1. Input: Real flexible-logger LogEngine (custom capturing sink + async Cap'n Proto
//    network sink) injected across AppConfig, conn_manager, lifecycle, notification,
//    teleremote, and spec.PublishSync.
// 2. Logic: Verifies compile-time 11-level parity, caller metadata preservation,
//    non-owning lifecycle teardown, and 100 framed transfers + 100 config reads
//    against in-process mock log-server and echo peers.
// 3. Output: Zero-skip deterministic cross-repository assertions under -race.
//
// KEY PARAMETERS:
// - t: Standard Go testing handle.
// =============================================================================

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	capnp "capnproto.org/go/capnp/v3"
	"github.com/stretchr/testify/require"

	distributed_config "github.com/Bastien-Antigravity/distributed-config"
	flex_factory "github.com/Bastien-Antigravity/flexible-logger/src/factory"
	flex_interfaces "github.com/Bastien-Antigravity/flexible-logger/src/interfaces"
	flex_models "github.com/Bastien-Antigravity/flexible-logger/src/models"
	flex_serializers "github.com/Bastien-Antigravity/flexible-logger/src/serializers"
	flex_sink "github.com/Bastien-Antigravity/flexible-logger/src/sink"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/conn_manager"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/logger"
	toolbox_network "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/network"
	toolbox_notif "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/notification"
	capnp_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/schemas/logger"
	toolbox_spec "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/spec"
	toolbox_tele "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/teleremote"
	toolbox_wiretap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/wiretap"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------

// Compile-time proof that microservice-toolbox's pure 11-level Logger interface
// is bidirectionally compatible with flexible-logger, universal-logger,
// safe-socket, and distributed-config with zero wrapper adapters.
var (
	_ toolbox_logger.Logger     = (flex_interfaces.Logger)(nil)
	_ toolbox_logger.Logger     = (unilog_interfaces.Logger)(nil)
	_ toolbox_logger.Logger     = (safesocket.Logger)(nil)
	_ toolbox_logger.Logger     = (distributed_config.Logger)(nil)
	_ safesocket.Logger         = (toolbox_logger.Logger)(nil)
	_ distributed_config.Logger = (toolbox_logger.Logger)(nil)
)

// -----------------------------------------------------------------------------

type capturedEntry struct {
	Level        flex_models.Level
	Message      string
	Filename     string
	LineNumber   string
	FunctionName string
}

type capturingFlexSink struct {
	mu      sync.Mutex
	entries []capturedEntry
}

func (s *capturingFlexSink) Write(entry *flex_models.LogEntry) error {
	defer entry.Release()
	s.mu.Lock()
	s.entries = append(s.entries, capturedEntry{
		Level:        entry.Level,
		Message:      entry.Message,
		Filename:     entry.Filename,
		LineNumber:   entry.LineNumber,
		FunctionName: entry.FunctionName,
	})
	s.mu.Unlock()
	return nil
}

func (s *capturingFlexSink) Close() error {
	return nil
}

func (s *capturingFlexSink) snapshot() []capturedEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capturedEntry, len(s.entries))
	copy(out, s.entries)
	return out
}

// -----------------------------------------------------------------------------

func TestMicroserviceToolboxLoggerDropIn_MultiModuleMetadataAndLifecycleIsolation(t *testing.T) {
	// 1. Mock web-interface /api/v1/register endpoint for spec.PublishSync
	var specRegCount atomic.Int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/register" && r.Method == http.MethodPost {
			specRegCount.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer hubSrv.Close()
	hubHost, hubPort, err := net.SplitHostPort(strings.TrimPrefix(hubSrv.URL, "http://"))
	require.NoError(t, err)

	// 2. Echo safe-socket server for conn_manager drop-in test
	echoSrv, err := safesocket.CreateServerWithConfig("auto-hello:toolbox-echo-srv", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
	}, true)
	require.NoError(t, err)
	defer func() { _ = echoSrv.Close() }()
	echoAddr, err := echoSrv.GetAddr()
	require.NoError(t, err)
	echoHost, echoPort, err := net.SplitHostPort(echoAddr)
	require.NoError(t, err)

	go func() {
		conn, aErr := echoSrv.Accept()
		if aErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		msg, rErr := conn.ReadMessage()
		if rErr != nil {
			return
		}
		_, _ = conn.Write(msg)
	}()

	// 3. Isolated temporary YAML config for AppConfig
	yamlPath := filepath.Join(t.TempDir(), "standalone.yaml")
	yamlBody := fmt.Sprintf(`common:
  name: dropin-toolbox-svc
capabilities:
  dropin_toolbox_svc:
    ip: "127.0.0.1"
    port: "19450"
  web_interface:
    ip: "%s"
    port: "%s"
  echo_peer:
    ip: "%s"
    port: "%s"
local:
  wiretap_enabled: "false"
  wiretap_startup_window_ms: "not-a-number"
`, hubHost, hubPort, echoHost, echoPort)
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlBody), 0600))
	t.Setenv("CONFIG_PATH", yamlPath)

	// 4. Pure flexible-logger LogEngine with structured entry capture sink and caller metadata enabled
	sink := &capturingFlexSink{}
	flexLog := flex_factory.CreateLogEngine("toolbox-dropin-flex", flex_models.LevelDebug, sink, true, 1.0)
	defer flexLog.Close()

	// 5. Inject pure flexible-logger directly across every toolbox module (zero wrappers)
	ac, err := toolbox_config.LoadConfigWithLogger("standalone", flexLog, nil)
	require.NoError(t, err)
	ac.SetLogger(flexLog)

	nm := conn_manager.NewNetworkManager(ac, flexLog)
	mc, err := nm.ConnectCapability("echo_peer", conn_manager.ModeBlocking)
	require.NoError(t, err)
	_, err = mc.Write([]byte("TOOLBOX_DROPIN_PING"))
	require.NoError(t, err)
	reply, err := mc.Receive()
	require.NoError(t, err)
	require.Equal(t, "TOOLBOX_DROPIN_PING", string(reply))

	lm := toolbox_lifecycle.NewManagerWithLogger(flexLog)
	var hookRan atomic.Bool
	lm.Register("dropin-hook", func() error {
		hookRan.Store(true)
		return nil
	})

	notifCli := toolbox_notif.NewClientWithTarget("127.0.0.1:19999", flexLog)
	require.NotNil(t, notifCli)

	// WireTap drop-in logger injection (malformed startup window emits WARNING via flexLog)
	toolbox_wiretap.Reset()
	toolbox_wiretap.Shutdown()
	toolbox_wiretap.ConfigureFromConfigWithLogger("dropin-toolbox-svc", ac, flexLog)

	// Network gRPCServer drop-in logger injection (Start/Stop emits INFO via flexLog)
	grpcSrv := toolbox_network.NewGRPCServerWithLogger("127.0.0.1:0", flexLog)
	grpcDone := make(chan struct{})
	go func() {
		defer close(grpcDone)
		_ = grpcSrv.Start()
	}()
	grpcDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(grpcDeadline) {
		found := false
		for _, e := range sink.snapshot() {
			if strings.Contains(e.Message, "GRPC Server listening") {
				found = true
				break
			}
		}
		if found {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// TeleClient drop-in logger injection against closed ephemeral port (verifies throttled reconnect)
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()
	teleCli := toolbox_tele.NewTeleClient("dropin-toolbox-svc", "127.0.0.1", closedPort, flexLog)
	teleCli.Start()
	time.Sleep(120 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = toolbox_spec.PublishSync(ctx, ac, flexLog, "dropin_toolbox_svc", toolbox_spec.ServiceSpec{
		Name:        "DropInToolboxSvc",
		Tag:         "dropin-toolbox-mfe",
		Layer:       "L1",
		Category:    "Test",
		Description: "Drop-in logger verification service",
		DocLink:     "README.md",
		Protocol:    "TCP",
		Framing:     "Port %s TCP",
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), specRegCount.Load())

	// 6. Close every toolbox module and execute lifecycle shutdown; caller-owned logger must stay alive
	require.NoError(t, mc.Close())
	require.NoError(t, notifCli.Close())
	teleCli.Close()
	grpcSrv.Stop()
	<-grpcDone
	toolbox_wiretap.Shutdown()
	toolbox_wiretap.SetEnabled(false)
	toolbox_wiretap.SetLogger(nil)
	toolbox_wiretap.Reset()
	lm.ExecuteCleanups()
	require.True(t, hookRan.Load())
	require.NoError(t, ac.Close())

	flexLog.Info("post-toolbox-shutdown-flex-alive")

	entries := sink.snapshot()
	require.NotEmpty(t, entries)

	var (
		sawConnLogon   bool
		sawConnLogout  bool
		sawSpecReg     bool
		sawLifecycle   bool
		sawWireTapWarn bool
		sawGRPCStart   bool
		sawGRPCStop    bool
		sawTeleConnect bool
		teleWarnCount  int
		sawPostAlive   bool
	)
	for _, e := range entries {
		// Caller metadata invariant: every captured LogEntry must carry real caller file/line/func
		// and never a toolbox logger wrapper shim frame.
		require.NotEmpty(t, e.Filename, "missing Filename for message %q", e.Message)
		require.NotEqual(t, "logger.go", filepath.Base(e.Filename), "wrapper shim frame leaked into caller Filename for %q", e.Message)
		require.NotEmpty(t, e.LineNumber, "missing LineNumber for message %q", e.Message)
		require.NotEqual(t, "0", e.LineNumber, "zero LineNumber for message %q", e.Message)
		require.NotEmpty(t, e.FunctionName, "missing FunctionName for message %q", e.Message)

		if e.Level == flex_models.LevelLogon && strings.Contains(e.Message, "Connected to") {
			sawConnLogon = true
		}
		if e.Level == flex_models.LevelLogout && (strings.Contains(e.Message, "Closed session") || strings.Contains(e.Message, "disconnected from")) {
			sawConnLogout = true
		}
		if strings.Contains(e.Message, "DropInToolboxSvc") {
			sawSpecReg = true
		}
		if strings.Contains(e.Message, "dropin-hook") {
			sawLifecycle = true
		}
		if e.Level == flex_models.LevelWarning && strings.Contains(e.Message, "wiretap_startup_window_ms") {
			sawWireTapWarn = true
		}
		if e.Level == flex_models.LevelInfo && strings.Contains(e.Message, "GRPC Server listening") {
			sawGRPCStart = true
		}
		if e.Level == flex_models.LevelInfo && strings.Contains(e.Message, "Stopping GRPC Server") {
			sawGRPCStop = true
		}
		if e.Level == flex_models.LevelInfo && strings.Contains(e.Message, "TeleClient connecting to") {
			sawTeleConnect = true
		}
		if e.Level == flex_models.LevelWarning && strings.Contains(e.Message, "TeleClient") {
			teleWarnCount++
		}
		if strings.Contains(e.Message, "post-toolbox-shutdown-flex-alive") {
			sawPostAlive = true
		}
	}

	require.True(t, sawConnLogon, "expected LOGON entry from conn_manager")
	require.True(t, sawConnLogout, "expected LOGOUT entry from conn_manager")
	require.True(t, sawSpecReg, "expected INFO entry from spec.PublishSync")
	require.True(t, sawLifecycle, "expected lifecycle shutdown log entry")
	require.True(t, sawWireTapWarn, "expected WARNING entry from wiretap.ConfigureFromConfigWithLogger")
	require.True(t, sawGRPCStart, "expected INFO entry from network.GRPCServer.Start")
	require.True(t, sawGRPCStop, "expected INFO entry from network.GRPCServer.Stop")
	require.True(t, sawTeleConnect, "expected INFO entry from teleremote.TeleClient.Start")
	require.LessOrEqual(t, teleWarnCount, 1, "expected 30s-throttled TeleClient reconnect warnings without log storm")
	require.True(t, sawPostAlive, "caller-owned flexible-logger must remain alive after all toolbox modules close")
}

// -----------------------------------------------------------------------------

func TestMicroserviceToolboxLoggerDropIn_NetworkSinkAntiRecursion(t *testing.T) {
	// 1. In-process Cap'n Proto log-ingestion server on safe-socket (no logger injected here)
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
			go func(c interface {
				ReadMessage() ([]byte, error)
				Close() error
			}) {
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

	// 2. Echo peer on safe-socket for 100 framed transfers
	echoSrv, err := safesocket.CreateServerWithConfig("auto-hello:app-echo-peer", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
	}, true)
	require.NoError(t, err)
	defer func() { _ = echoSrv.Close() }()
	echoAddr, err := echoSrv.GetAddr()
	require.NoError(t, err)
	echoHost, echoPort, err := net.SplitHostPort(echoAddr)
	require.NoError(t, err)

	const frameCount = 100
	echoDone := make(chan error, 1)
	go func() {
		conn, aErr := echoSrv.Accept()
		if aErr != nil {
			echoDone <- aErr
			return
		}
		defer func() { _ = conn.Close() }()
		for i := 0; i < frameCount; i++ {
			payload, rErr := conn.ReadMessage()
			if rErr != nil {
				echoDone <- rErr
				return
			}
			if _, wErr := conn.Write(payload); wErr != nil {
				echoDone <- wErr
				return
			}
		}
		echoDone <- nil
	}()

	// 3. Boot AppConfig pointing to both mock-log-server and app-echo-peer
	yamlPath := filepath.Join(t.TempDir(), "standalone.yaml")
	yamlBody := fmt.Sprintf(`common:
  name: toolbox-antirecursion-app
capabilities:
  log_server:
    ip: "%s"
    port: "%s"
  app_echo:
    ip: "%s"
    port: "%s"
`, logHost, logPort, echoHost, echoPort)
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlBody), 0600))
	t.Setenv("CONFIG_PATH", yamlPath)

	ac, err := toolbox_config.LoadConfig("standalone", nil)
	require.NoError(t, err)
	defer func() { _ = ac.Close() }()

	// 4. Build flexible-logger whose async Cap'n Proto sink streams over conn_manager (unlogged sink manager)
	sinkNM := conn_manager.NewPerformanceStrategy(nil)
	logConn := sinkNM.Connect(&logHost, &logPort, nil, "auto-hello:toolbox-logger-sink", conn_manager.ModeBlocking)
	require.NotNil(t, logConn)
	defer func() { _ = logConn.Close() }()

	netWriterSink := flex_sink.NewWriterSink(logConn, flex_serializers.NewCapnpSerializer())
	asyncSink := flex_sink.NewAsyncSink(netWriterSink, 1024)
	appFlexLogger := flex_factory.CreateLogEngine("toolbox-app", flex_models.LevelDebug, asyncSink, false, 1.0)

	// 5. Inject network-backed flexible-logger into AppConfig & application conn_manager
	ac.SetLogger(appFlexLogger)
	appNM := conn_manager.NewNetworkManager(ac, appFlexLogger)
	appConn, err := appNM.ConnectCapability("app_echo", conn_manager.ModeBlocking)
	require.NoError(t, err)

	// 6. Exchange 100 application frames + 100 hot-path AppConfig reads (must emit zero hot-path logs!)
	for i := 0; i < frameCount; i++ {
		want := fmt.Sprintf("TOOLBOX_FRAME_%03d", i)
		_, wErr := appConn.Write([]byte(want))
		require.NoError(t, wErr)
		got, rErr := appConn.Receive()
		require.NoError(t, rErr)
		require.Equal(t, want, string(got))

		addr, aErr := ac.GetListenAddr("app_echo")
		require.NoError(t, aErr)
		require.Equal(t, echoAddr, addr)
	}

	require.NoError(t, appConn.Close())
	require.NoError(t, <-echoDone)

	appFlexLogger.Info("toolbox-antirecursion-sentinel")
	appFlexLogger.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		receivedMu.Lock()
		joined := strings.Join(receivedLogs, "\n")
		receivedMu.Unlock()
		if strings.Contains(joined, "toolbox-antirecursion-sentinel") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	receivedMu.Lock()
	snapshot := append([]string(nil), receivedLogs...)
	receivedMu.Unlock()
	joined := strings.Join(snapshot, "\n")

	require.Contains(t, joined, "logon:ManagedConnection: Connected to")
	require.Contains(t, joined, "logout:ManagedConnection: Closed session to")
	require.Contains(t, joined, "logout:SocketClient")
	require.Contains(t, joined, "toolbox-antirecursion-sentinel")

	gotFrames := totalFrames.Load()
	require.Less(t, gotFrames, int64(40), "unexpected log amplification (%d frames) — possible hot-path logging recursion", gotFrames)
}
