package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Zone-2 cross-repository drop-in logger replacement scenarios validating that
// flexible-logger, universal-logger, distributed-config, and microservice-toolbox
// loggers plug directly into safe-socket with zero adapters, zero lifecycle
// ownership leaks, and zero recursive feedback loops when logger network sinks
// stream over safe-socket itself.
//
// DATA FLOW:
// 1. Input: Real ecosystem loggers (flexible-logger, universal-logger, toolbox,
//    distconf) injected directly into safesocket.SocketConfig.Logger and SetLogger.
// 2. Logic: Exercises compile-time interface satisfaction, close lifecycle isolation,
//    and an in-process Cap'n Proto log-ingestion server fed by flexible-logger
//    over safe-socket while that same logger logs safe-socket lifecycle/security events.
// 3. Output: Zero-skip deterministic cross-repository assertions under -race.
//
// KEY PARAMETERS:
// - t: Standard Go testing handle.
// =============================================================================

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	capnp "capnproto.org/go/capnp/v3"
	"github.com/stretchr/testify/require"

	distconf_utils "github.com/Bastien-Antigravity/distributed-config/src/utils"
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
)

// -----------------------------------------------------------------------------

// Compile-time proof that all four ecosystem logger interfaces satisfy safesocket.Logger
// directly with zero wrapper adapters and without requiring Close() ownership.
var (
	_ safesocket.Logger = (flex_interfaces.Logger)(nil)
	_ safesocket.Logger = (unilog_interfaces.Logger)(nil)
	_ safesocket.Logger = (toolbox_logger.Logger)(nil)
	_ safesocket.Logger = (distconf_utils.Logger)(nil)
)

// -----------------------------------------------------------------------------

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// -----------------------------------------------------------------------------

func TestSafeSocketLoggerDropIn_MultiLoggerAndLifecycleIsolation(t *testing.T) {
	// 1. Real flexible-logger LogEngine writing text entries into an in-memory buffer
	flexBuf := &syncBuffer{}
	flexSink := flex_sink.NewWriterSink(flexBuf, flex_serializers.NewTextSerializer())
	flexLog := flex_factory.CreateLogEngine("dropin-flex", flex_models.LevelDebug, flexSink, false, 1.0)
	defer flexLog.Close()

	// 2. Real universal-logger UniLog wrapping a second flexible-logger engine
	uniBuf := &syncBuffer{}
	uniSink := flex_sink.NewWriterSink(uniBuf, flex_serializers.NewTextSerializer())
	uniBase := flex_factory.CreateLogEngine("dropin-unilog", flex_models.LevelDebug, uniSink, false, 1.0)
	uniLog := unilog_logger.NewUniLog(uniBase)
	uniLog.AddMetadata("component", "dropin-test")
	defer uniLog.Close()

	// 3. Direct drop-in into ServerSocket (flexible-logger) & ClientSocket (universal-logger)
	srv, err := safesocket.CreateServerWithConfig("auto-hello:dropin-srv", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode: "auto",
		Logger:  flexLog,
	}, true)
	require.NoError(t, err)
	addr, err := srv.GetAddr()
	require.NoError(t, err)

	srvDone := make(chan error, 1)
	go func() {
		conn, aErr := srv.Accept()
		if aErr != nil {
			srvDone <- aErr
			return
		}
		defer func() { _ = conn.Close() }()
		msg, rErr := conn.ReadMessage()
		if rErr != nil {
			srvDone <- rErr
			return
		}
		_, wErr := conn.Write(msg)
		srvDone <- wErr
	}()

	cli, err := safesocket.CreateClientWithConfig("auto-hello:dropin-cli", addr, safesocket.SocketConfig{
		TLSMode: "auto",
		Logger:  uniLog,
	}, true)
	require.NoError(t, err)

	// Hot-swap to toolbox & distconf loggers via SetLogger, then restore uniLog to verify parity
	cli.SetLogger(toolbox_logger.EnsureSafeLogger(nil))
	cli.SetLogger(distconf_utils.EnsureSafeLogger(nil))
	cli.SetLogger(uniLog)

	require.NoError(t, cli.Send([]byte("DROPIN_PING")))
	reply, err := cli.Receive()
	require.NoError(t, err)
	require.Equal(t, "DROPIN_PING", string(reply))

	// Close both sockets and confirm neither logger was closed by safe-socket
	require.NoError(t, cli.Close())
	require.NoError(t, <-srvDone)
	require.NoError(t, srv.Close())

	flexLog.Info("post-socket-close-flex-alive")
	uniLog.Info("post-socket-close-unilog-alive")

	flexOutput := flexBuf.String()
	require.Contains(t, flexOutput, "listening on")
	require.Contains(t, flexOutput, "peer \"dropin-cli\" connected")
	require.Contains(t, flexOutput, "peer \"dropin-cli\" disconnected")
	require.Contains(t, flexOutput, "shutting down listener")
	require.Contains(t, flexOutput, "post-socket-close-flex-alive")

	uniOutput := uniBuf.String()
	require.Contains(t, uniOutput, "connected to")
	require.Contains(t, uniOutput, "disconnected from")
	require.Contains(t, uniOutput, "post-socket-close-unilog-alive")
}

// -----------------------------------------------------------------------------

func TestSafeSocketLoggerDropIn_NetworkSinkOverSafeSocketAntiRecursion(t *testing.T) {
	// 1. In-process Cap'n Proto log-ingestion server running on safe-socket (no logger injected here)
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

	// 2. Build a flexible-logger whose async Cap'n Proto sink streams OVER safe-socket via conn_manager
	nm := conn_manager.NewPerformanceStrategy(nil)
	logConn := nm.Connect(&logHost, &logPort, nil, "auto-hello:app-logger-sink", conn_manager.ModeBlocking)
	require.NotNil(t, logConn)

	netWriterSink := flex_sink.NewWriterSink(logConn, flex_serializers.NewCapnpSerializer())
	asyncSink := flex_sink.NewAsyncSink(netWriterSink, 1024)
	appFlexLogger := flex_factory.CreateLogEngine("app-service", flex_models.LevelDebug, asyncSink, false, 1.0)

	// 3. Inject THAT EXACT flexible-logger instance into BOTH application SafeSocket server & client
	appSrv, err := safesocket.CreateServerWithConfig("auto-hello:app-srv", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:          "auto",
		HandshakeTimeout: 300 * time.Millisecond,
		ShutdownTimeout:  1 * time.Second,
		Logger:           appFlexLogger,
	}, true)
	require.NoError(t, err)
	appAddr, err := appSrv.GetAddr()
	require.NoError(t, err)

	const messageCount = 100
	appSrvDone := make(chan error, 1)
	go func() {
		// First accept rejects a malformed non-Hello probe (emits WARNING)
		if badConn, badErr := appSrv.Accept(); badErr == nil {
			_ = badConn.Close()
			appSrvDone <- fmt.Errorf("expected malformed probe to fail handshake")
			return
		}
		// Second accept handles the legitimate client exchanging 100 messages
		conn, aErr := appSrv.Accept()
		if aErr != nil {
			appSrvDone <- aErr
			return
		}
		defer func() { _ = conn.Close() }()
		for i := 0; i < messageCount; i++ {
			payload, rErr := conn.ReadMessage()
			if rErr != nil {
				appSrvDone <- rErr
				return
			}
			if _, wErr := conn.Write(payload); wErr != nil {
				appSrvDone <- wErr
				return
			}
		}
		appSrvDone <- nil
	}()

	// Send malformed handshake probe to trigger cold-path WARNING log
	badProbe, err := net.DialTimeout("tcp", appAddr, time.Second)
	require.NoError(t, err)
	_, _ = badProbe.Write([]byte{0x00, 0x00, 0x00, 0x04, 'B', 'A', 'D', '!'})
	_ = badProbe.Close()
	time.Sleep(50 * time.Millisecond)

	// Legitimate client exchanges 100 framed request/response payloads (zero hot-path log amplification!)
	appCli, err := safesocket.CreateClientWithConfig("auto-hello:app-cli", appAddr, safesocket.SocketConfig{
		TLSMode: "auto",
		Logger:  appFlexLogger,
	}, true)
	require.NoError(t, err)

	for i := 0; i < messageCount; i++ {
		want := fmt.Sprintf("APP_FRAME_%03d", i)
		require.NoError(t, appCli.Send([]byte(want)))
		got, rErr := appCli.Receive()
		require.NoError(t, rErr)
		require.Equal(t, want, string(got))
	}

	require.NoError(t, appCli.Close())
	require.NoError(t, <-appSrvDone)
	require.NoError(t, appSrv.Close())

	// Flush and close flexible-logger cleanly so all async network log frames arrive
	appFlexLogger.Info("app-final-sentinel")
	appFlexLogger.Close()

	// Wait up to 2s for final sentinel to reach mock-log-server
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		receivedMu.Lock()
		joined := strings.Join(receivedLogs, "\n")
		receivedMu.Unlock()
		if strings.Contains(joined, "app-final-sentinel") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	receivedMu.Lock()
	snapshot := append([]string(nil), receivedLogs...)
	receivedMu.Unlock()
	joined := strings.Join(snapshot, "\n")

	require.Contains(t, joined, "listening on")
	require.Contains(t, joined, "handshake failed")
	require.Contains(t, joined, "peer \"app-cli\" connected")
	require.Contains(t, joined, "peer \"app-cli\" disconnected")
	require.Contains(t, joined, "shutting down listener")
	require.Contains(t, joined, "app-final-sentinel")

	// Anti-recursion invariant: 100 Send/Receive pairs must NOT emit per-frame logs.
	// Expected total frames is small (~7-12 cold-path lifecycle/security events), well below 40.
	gotFrames := totalFrames.Load()
	require.Less(t, gotFrames, int64(40), "unexpected log amplification (%d frames) — possible hot-path logging recursion", gotFrames)
}
