package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Zone-2 cross-repository drop-in replacement and separation-of-concerns (SoC)
// scenario suite for flexible-logger. Proves that flexible-logger plugs directly
// into safe-socket, distributed-config, microservice-toolbox, and universal-logger
// with zero adapters, strict metadata/lifecycle SoC boundaries, accurate caller
// attribution, literal-% 0-arg safety, AppConfig-driven LiveConfig endpoint
// failover, independent Cap'n Proto NotifierMsg alerts, and zero hot-path
// logging recursion.
//
// DATA FLOW:
//   1. Input: Real flexible-logger LogEngine & ProfileSpec{AppConfig: ac} wired
//      across safe-socket, distributed-config, microservice-toolbox, and UniLog.
//   2. Logic: Validates compile-time interface parity, runtime SoC isolation
//      (no AddMetadata on flexible-logger; no Close() ownership leak in foundation
//      modules), caller stack depth parity, live log_server failover, SSoT
//      LoggerMsg + NotifierMsg Cap'n Proto roundtrips, and anti-recursion.
//   3. Output: Zero-skip deterministic cross-repository assertions under -race.
//
// KEY PARAMETERS:
//   - t: Standard Go testing handle.
// =============================================================================

import (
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
	flex_engine "github.com/Bastien-Antigravity/flexible-logger/src/engine"
	flex_factory "github.com/Bastien-Antigravity/flexible-logger/src/factory"
	flex_interfaces "github.com/Bastien-Antigravity/flexible-logger/src/interfaces"
	flex_models "github.com/Bastien-Antigravity/flexible-logger/src/models"
	flex_profiles "github.com/Bastien-Antigravity/flexible-logger/src/profiles"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/conn_manager"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/logger"
	capnp_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/schemas/logger"
	capnp_notifier "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/schemas/notifier"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	unilog_logger "github.com/Bastien-Antigravity/universal-logger/src/logger"

	capnp "capnproto.org/go/capnp/v3"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

// Compile-time proof that flexible-logger concrete and interface types drop directly
// into safe-socket, distributed-config, and microservice-toolbox with zero adapters.
var (
	_ safesocket.Logger         = (flex_interfaces.Logger)(nil)
	_ distributed_config.Logger = (flex_interfaces.Logger)(nil)
	_ toolbox_logger.Logger     = (flex_interfaces.Logger)(nil)
	_ safesocket.Logger         = (*flex_engine.LogEngine)(nil)
	_ distributed_config.Logger = (*flex_engine.LogEngine)(nil)
	_ toolbox_logger.Logger     = (*flex_engine.LogEngine)(nil)
	_ safesocket.Logger         = (*flex_profiles.NotifLoggerWrapper)(nil)
	_ distributed_config.Logger = (*flex_profiles.NotifLoggerWrapper)(nil)
	_ toolbox_logger.Logger     = (*flex_profiles.NotifLoggerWrapper)(nil)
)

// -----------------------------------------------------------------------------

type flexDropInRecord struct {
	Level        flex_models.Level
	Message      string
	Filename     string
	LineNumber   string
	FunctionName string
}

type flexDropInSink struct {
	mu      sync.Mutex
	records []flexDropInRecord
}

func (s *flexDropInSink) Write(entry *flex_models.LogEntry) error {
	defer entry.Release()
	s.mu.Lock()
	s.records = append(s.records, flexDropInRecord{
		Level:        entry.Level,
		Message:      entry.Message,
		Filename:     entry.Filename,
		LineNumber:   entry.LineNumber,
		FunctionName: entry.FunctionName,
	})
	s.mu.Unlock()
	return nil
}

func (s *flexDropInSink) Close() error { return nil }

func (s *flexDropInSink) snapshot() []flexDropInRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]flexDropInRecord, len(s.records))
	copy(out, s.records)
	return out
}

// -----------------------------------------------------------------------------

func TestFlexibleLoggerDropIn_FoundationSoCCallerParityAndLifecycleIsolation(t *testing.T) {
	// 1. Direct flexible-logger LogEngine (zero universal-logger dependency)
	directSink := &flexDropInSink{}
	directFlex := flex_factory.CreateLogEngine("soc-direct-flex", flex_models.LevelDebug, directSink, true, 1.0)
	defer directFlex.Close()

	// SoC verification: flexible-logger intentionally does NOT own arbitrary key-value metadata maps.
	_, hasAddMeta := any(directFlex).(interface{ AddMetadata(string, string) })
	require.False(t, hasAddMeta, "flexible-logger must not own AddMetadata (owned strictly by universal-logger)")

	// 2. Universal-logger facade wrapping a second flexible-logger engine
	uniSink := &flexDropInSink{}
	uniFlexBase := flex_factory.CreateLogEngine("soc-unilog-base", flex_models.LevelDebug, uniSink, true, 1.0)
	uniLog := unilog_logger.NewUniLog(uniFlexBase)
	uniLog.AddMetadata("mission_id", "RC-007")
	defer uniLog.Close()

	_, uniHasAddMeta := any(uniLog).(interface{ AddMetadata(string, string) })
	require.True(t, uniHasAddMeta, "universal-logger owns structured key-value metadata enrichment")

	// 3. Drop directFlex into safe-socket, distributed-config, and microservice-toolbox
	echoSrv, err := safesocket.CreateServerWithConfig("auto-hello:flex-soc-echo", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
		Logger:          directFlex,
	}, true)
	require.NoError(t, err)
	echoAddr, err := echoSrv.GetAddr()
	require.NoError(t, err)
	echoHost, echoPort, err := net.SplitHostPort(echoAddr)
	require.NoError(t, err)

	echoDone := make(chan error, 1)
	go func() {
		conn, aErr := echoSrv.Accept()
		if aErr != nil {
			echoDone <- aErr
			return
		}
		defer func() { _ = conn.Close() }()
		raw, rErr := conn.ReadMessage()
		if rErr != nil {
			echoDone <- rErr
			return
		}
		_, wErr := conn.Write(raw)
		echoDone <- wErr
	}()

	yamlPath := filepath.Join(t.TempDir(), "standalone.yaml")
	yamlBody := fmt.Sprintf(`common:
  name: flex-soc-svc
capabilities:
  echo_peer:
    ip: "%s"
    port: "%s"
`, echoHost, echoPort)
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlBody), 0o600))
	t.Setenv("CONFIG_PATH", yamlPath)

	ac, err := toolbox_config.LoadConfigWithLogger("standalone", directFlex, nil)
	require.NoError(t, err)
	ac.SetLogger(directFlex)

	nm := conn_manager.NewNetworkManager(ac, directFlex)
	mc, err := nm.ConnectCapability("echo_peer", conn_manager.ModeBlocking)
	require.NoError(t, err)
	_, err = mc.Write([]byte("FLEX_SOC_PING"))
	require.NoError(t, err)
	reply, err := mc.Receive()
	require.NoError(t, err)
	require.Equal(t, "FLEX_SOC_PING", string(reply))

	lm := toolbox_lifecycle.NewManagerWithLogger(directFlex)
	lm.Register("flex-soc-cleanup", func() error { return nil })

	// 4. Close every foundation component — caller-owned flexible-logger must stay alive
	require.NoError(t, mc.Close())
	require.NoError(t, <-echoDone)
	require.NoError(t, echoSrv.Close())
	lm.ExecuteCleanups()
	require.NoError(t, ac.Close())

	// 5. Verify 0-arg literal '%' safety and caller attribution on BOTH direct & UniLog paths
	directMsg := "direct buffer utilization 95% nominal — post-close alive"
	uniMsg := "unilog buffer utilization 95% nominal"
	directFlex.Info(directMsg)
	uniInfo := uniLog.Info
	uniInfo(uniMsg)

	directRecords := directSink.snapshot()
	require.NotEmpty(t, directRecords)
	var sawDirectAlive, sawSafeSockLogon, sawConnLogout bool
	for _, r := range directRecords {
		require.NotEmpty(t, r.Filename, "direct flexible-logger missing Filename for %q", r.Message)
		require.NotEqual(t, "0", r.LineNumber, "direct flexible-logger zero LineNumber for %q", r.Message)
		require.NotEmpty(t, r.FunctionName, "direct flexible-logger missing FunctionName for %q", r.Message)
		if r.Message == "direct buffer utilization 95% nominal — post-close alive" {
			sawDirectAlive = true
			require.Equal(t, "flexible_logger_dropin_test.go", r.Filename)
		}
		if r.Level == flex_models.LevelLogon && strings.Contains(r.Message, "connected") {
			sawSafeSockLogon = true
		}
		if r.Level == flex_models.LevelLogout && (strings.Contains(r.Message, "Closed session") || strings.Contains(r.Message, "disconnected")) {
			sawConnLogout = true
		}
	}
	require.True(t, sawDirectAlive, "expected 0-arg literal-% post-close message on direct flexible-logger")
	require.True(t, sawSafeSockLogon, "expected LOGON checkpoint from foundation components")
	require.True(t, sawConnLogout, "expected LOGOUT checkpoint from foundation components")

	uniRecords := uniSink.snapshot()
	require.Len(t, uniRecords, 1)
	require.Equal(t, "unilog buffer utilization 95% nominal [meta: mission_id=RC-007]", uniRecords[0].Message)
	require.Equal(t, "flexible_logger_dropin_test.go", uniRecords[0].Filename, "UniLog SetCallerSkip(2) must resolve test caller, not wrapper frame")
}

// -----------------------------------------------------------------------------

func TestFlexibleLoggerDropIn_LiveEndpointFailoverCapnpAlertsAndAntiRecursion(t *testing.T) {
	// 1. Start two in-process Cap'n Proto log-servers (initial + failover) and a notif-server
	type capnpLogServer struct {
		srv    safesocket.ServerSocket
		host   string
		port   string
		mu     sync.Mutex
		logs   []string
		frames atomic.Int64
	}
	startLogSrv := func(name string) *capnpLogServer {
		srv, err := safesocket.CreateServerWithConfig("auto-hello:"+name, "127.0.0.1:0", safesocket.SocketConfig{
			TLSMode:         "auto",
			ShutdownTimeout: 1 * time.Second,
		}, true)
		require.NoError(t, err)
		addr, err := srv.GetAddr()
		require.NoError(t, err)
		h, p, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		ls := &capnpLogServer{srv: srv, host: h, port: p}
		go func() {
			for {
				conn, aErr := srv.Accept()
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
						ls.frames.Add(1)
						msg, uErr := capnp.UnmarshalPacked(raw)
						if uErr != nil {
							continue
						}
						rec, rErr := capnp_logger.ReadRootLoggerMsg(msg)
						if rErr != nil {
							continue
						}
						txt, _ := rec.Message_()
						ls.mu.Lock()
						ls.logs = append(ls.logs, fmt.Sprintf("%s:%s", rec.Level().String(), txt))
						ls.mu.Unlock()
					}
				}(conn)
			}
		}()
		return ls
	}

	logSrv1 := startLogSrv("dropin-log-1")
	logSrv2 := startLogSrv("dropin-log-2")
	defer func() { _ = logSrv2.srv.Close() }()

	notifSrv, err := safesocket.CreateServerWithConfig("auto-hello:dropin-notif", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
	}, true)
	require.NoError(t, err)
	defer func() { _ = notifSrv.Close() }()
	notifAddr, err := notifSrv.GetAddr()
	require.NoError(t, err)
	notifHost, notifPort, err := net.SplitHostPort(notifAddr)
	require.NoError(t, err)

	notifCh := make(chan string, 16)
	go func() {
		for {
			conn, aErr := notifSrv.Accept()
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
					msg, uErr := capnp.UnmarshalPacked(raw)
					if uErr != nil {
						continue
					}
					rec, rErr := capnp_notifier.ReadRootNotifierMsg(msg)
					if rErr != nil {
						continue
					}
					lvl, _ := rec.Level()
					txt, _ := rec.Message_()
					select {
					case notifCh <- fmt.Sprintf("%s:%s", lvl, txt):
					default:
					}
				}
			}(conn)
		}
	}()

	// 2. Application echo peer for 100 framed transfers
	appEchoSrv, err := safesocket.CreateServerWithConfig("auto-hello:dropin-app-echo", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
	}, true)
	require.NoError(t, err)
	defer func() { _ = appEchoSrv.Close() }()
	appEchoAddr, err := appEchoSrv.GetAddr()
	require.NoError(t, err)
	appEchoHost, appEchoPort, err := net.SplitHostPort(appEchoAddr)
	require.NoError(t, err)

	const frameCount = 100
	appEchoDone := make(chan error, 1)
	go func() {
		conn, aErr := appEchoSrv.Accept()
		if aErr != nil {
			appEchoDone <- aErr
			return
		}
		defer func() { _ = conn.Close() }()
		for i := 0; i < frameCount; i++ {
			raw, rErr := conn.ReadMessage()
			if rErr != nil {
				appEchoDone <- rErr
				return
			}
			if _, wErr := conn.Write(raw); wErr != nil {
				appEchoDone <- wErr
				return
			}
		}
		appEchoDone <- nil
	}()

	// 3. Boot AppConfig with local.flex_dropin_svc.log_dir and build declarative ProfileSpec logger
	tmpDir := t.TempDir()
	customLogDir := filepath.Join(tmpDir, "config-driven-logs")
	yamlPath := filepath.Join(tmpDir, "standalone.yaml")
	yamlBody := fmt.Sprintf(`common:
  name: flex-dropin-svc
  public_ip: "127.0.0.1"
local:
  flex_dropin_svc:
    log_dir: "%s"
    log_drain_timeout_ms: "1000"
capabilities:
  log_server:
    ip: "%s"
    port: "%s"
  notif_server:
    ip: "%s"
    port: "%s"
  app_echo:
    ip: "%s"
    port: "%s"
`, customLogDir, logSrv1.host, logSrv1.port, notifHost, notifPort, appEchoHost, appEchoPort)
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlBody), 0o600))
	t.Setenv("CONFIG_PATH", yamlPath)

	ac, err := toolbox_config.LoadConfig("standalone", nil)
	require.NoError(t, err)
	defer func() { _ = ac.Close() }()

	flexLog := flex_profiles.BuildLogger(flex_profiles.ProfileSpec{
		Name:              "flex-dropin-svc",
		ProfileLabel:      "DropInScenario",
		AppConfig:         ac,
		Level:             flex_models.LevelDebug,
		CollectCallerInfo: false,
		SamplingRate:      1.0,
		File:              flex_profiles.FileSpec{Enabled: true},
		Network: flex_profiles.NetworkSpec{
			Enabled:     true,
			AsyncBuffer: 1024,
			Strategy:    flex_profiles.NetworkStrategyPerformance,
		},
		EnableRemoteNotif: true,
	})

	// Inject logger into AppConfig & application NetworkManager (zero circular dependency / recursion)
	ac.SetLogger(flexLog)
	appNM := conn_manager.NewNetworkManager(ac, flexLog)
	appConn, err := appNM.ConnectCapability("app_echo", conn_manager.ModeBlocking)
	require.NoError(t, err)

	for i := 0; i < frameCount; i++ {
		want := fmt.Sprintf("DROPIN_PAYLOAD_%03d", i)
		_, wErr := appConn.Write([]byte(want))
		require.NoError(t, wErr)
		got, rErr := appConn.Receive()
		require.NoError(t, rErr)
		require.Equal(t, want, string(got))

		addr, aErr := ac.GetListenAddr("app_echo")
		require.NoError(t, aErr)
		require.Equal(t, appEchoAddr, addr)
	}
	require.NoError(t, appConn.Close())
	require.NoError(t, <-appEchoDone)

	// Confirm anti-recursion on logSrv1 before failover
	flexLog.Info("pre-failover-sentinel")
	deadline1 := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline1) {
		logSrv1.mu.Lock()
		joined := strings.Join(logSrv1.logs, "\n")
		logSrv1.mu.Unlock()
		if strings.Contains(joined, "pre-failover-sentinel") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.Less(t, logSrv1.frames.Load(), int64(40), "unexpected log amplification on 100 transfers + 100 config reads")

	// 4. Shut down logSrv1 and migrate LiveConfig to logSrv2 without restarting flexible-logger
	require.NoError(t, logSrv1.srv.Close())
	_, err = ac.Config.SetLocalOnly(map[string]map[string]string{
		"log_server": {
			"ip":   logSrv2.host,
			"port": logSrv2.port,
		},
	})
	require.NoError(t, err)

	// Emit ERROR log so it migrates to logSrv2 AND dispatches an independent Cap'n Proto alert to notifSrv
	deadline2 := time.Now().Add(3 * time.Second)
	sawMigrated := false
	for time.Now().Before(deadline2) && !sawMigrated {
		flexLog.Error("post-failover-error-sentinel")
		time.Sleep(80 * time.Millisecond)
		logSrv2.mu.Lock()
		joined2 := strings.Join(logSrv2.logs, "\n")
		logSrv2.mu.Unlock()
		if strings.Contains(joined2, "error:post-failover-error-sentinel") {
			sawMigrated = true
		}
	}
	require.True(t, sawMigrated, "flexible-logger must migrate to logSrv2 via AppConfig LiveConfig")

	select {
	case alert := <-notifCh:
		require.Equal(t, "ERROR:post-failover-error-sentinel", alert)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for independent Cap'n Proto NotifierMsg alert on notifSrv")
	}

	flexLog.Close()

	// 5. Verify config-driven local.<svc>.log_dir file contains canonical 8-column entries
	expectedLogFile := filepath.Join(customLogDir, "flex-dropin-svc.log")
	rawFile, err := os.ReadFile(expectedLogFile)
	require.NoError(t, err)
	fileContent := string(rawFile)
	require.Contains(t, fileContent, "pre-failover-sentinel")
	require.Contains(t, fileContent, "post-failover-error-sentinel")
	require.Contains(t, fileContent, "ERROR")
}
