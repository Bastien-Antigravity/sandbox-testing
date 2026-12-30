package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Zone-2 cross-repository drop-in replacement and separation-of-concerns (SoC)
// scenario suite for universal-logger. Proves that universal-logger (*UniLog and
// interfaces.Logger) plugs directly into safe-socket, distributed-config,
// microservice-toolbox, and flexible-logger with zero adapters, strict metadata
// and lifecycle SoC boundaries, accurate SetCallerSkip(2) attribution, 0-arg
// literal-% safety, AppConfig-propagated local.<svc>.log_dir + LiveConfig
// failover, strict live logger.level hot-reload + SetOnLevelChange observer,
// dual remote Cap'n Proto NotifierMsg + local NotifQueue alerts, and zero
// hot-path logging recursion.
//
// DATA FLOW:
//   1. Input: Real universal-logger UniLog & BootstrapOptions{AppConfig: ac}
//      wired across safe-socket, distributed-config, and microservice-toolbox.
//   2. Logic: Validates compile-time interface parity, runtime SoC isolation,
//      caller stack attribution, live level sync, log_server failover, SSoT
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
	flex_factory "github.com/Bastien-Antigravity/flexible-logger/src/factory"
	flex_interfaces "github.com/Bastien-Antigravity/flexible-logger/src/interfaces"
	flex_models "github.com/Bastien-Antigravity/flexible-logger/src/models"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/conn_manager"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/logger"
	capnp_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/schemas/logger"
	capnp_notifier "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/schemas/notifier"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	unilog_bootstrap "github.com/Bastien-Antigravity/universal-logger/src/bootstrap"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
	unilog_logger "github.com/Bastien-Antigravity/universal-logger/src/logger"
	unilog_utils "github.com/Bastien-Antigravity/universal-logger/src/utils"

	capnp "capnproto.org/go/capnp/v3"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

// Compile-time proof that universal-logger concrete and interface types drop directly
// into safe-socket, distributed-config, microservice-toolbox, and flexible-logger with zero adapters.
var (
	_ safesocket.Logger         = (unilog_interfaces.Logger)(nil)
	_ distributed_config.Logger = (unilog_interfaces.Logger)(nil)
	_ toolbox_logger.Logger     = (unilog_interfaces.Logger)(nil)
	_ flex_interfaces.Logger    = (unilog_interfaces.Logger)(nil)
	_ safesocket.Logger         = (*unilog_logger.UniLog)(nil)
	_ distributed_config.Logger = (*unilog_logger.UniLog)(nil)
	_ toolbox_logger.Logger     = (*unilog_logger.UniLog)(nil)
	_ flex_interfaces.Logger    = (*unilog_logger.UniLog)(nil)
)

// -----------------------------------------------------------------------------

type uniDropInRecord struct {
	Level        flex_models.Level
	Message      string
	Filename     string
	LineNumber   string
	FunctionName string
	Module       string
}

type uniDropInSink struct {
	mu      sync.Mutex
	records []uniDropInRecord
}

func (s *uniDropInSink) Write(entry *flex_models.LogEntry) error {
	defer entry.Release()
	s.mu.Lock()
	s.records = append(s.records, uniDropInRecord{
		Level:        entry.Level,
		Message:      entry.Message,
		Filename:     entry.Filename,
		LineNumber:   entry.LineNumber,
		FunctionName: entry.FunctionName,
		Module:       entry.Module,
	})
	s.mu.Unlock()
	return nil
}

func (s *uniDropInSink) Close() error { return nil }

func (s *uniDropInSink) snapshot() []uniDropInRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]uniDropInRecord, len(s.records))
	copy(out, s.records)
	return out
}

// -----------------------------------------------------------------------------

func TestUniversalLoggerDropIn_FoundationSoCCallerParityAndLifecycleIsolation(t *testing.T) {
	// 1. Construct a real universal-logger UniLog facade wrapping a flexible-logger engine
	uniSink := &uniDropInSink{}
	flexBase := flex_factory.CreateLogEngine("unilog-soc-engine", flex_models.LevelDebug, uniSink, true, 1.0)

	// SoC verification: flexible-logger does NOT own metadata maps; universal-logger owns them
	_, flexHasAddMeta := any(flexBase).(interface{ AddMetadata(string, string) })
	require.False(t, flexHasAddMeta, "flexible-logger must not own AddMetadata (owned strictly by universal-logger)")

	uniLog := unilog_logger.NewUniLog(flexBase)
	uniLog.AddMetadata("mission_id", "RC-009")
	uniLog.AddMetadata("mod", "soc-dropin")
	defer uniLog.Close()

	_, uniHasAddMeta := any(uniLog).(interface{ AddMetadata(string, string) })
	require.True(t, uniHasAddMeta, "universal-logger owns structured key-value metadata enrichment")

	// 2. Drop uniLog directly (zero adapter) into safe-socket, distributed-config, and microservice-toolbox
	echoSrv, err := safesocket.CreateServerWithConfig("auto-hello:unilog-soc-echo", "127.0.0.1:0", safesocket.SocketConfig{
		TLSMode:         "auto",
		ShutdownTimeout: 1 * time.Second,
		Logger:          uniLog,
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
  name: unilog-soc-svc
capabilities:
  echo_peer:
    ip: "%s"
    port: "%s"
`, echoHost, echoPort)
	require.NoError(t, os.WriteFile(yamlPath, []byte(yamlBody), 0o600))
	t.Setenv("CONFIG_PATH", yamlPath)

	ac, err := toolbox_config.LoadConfigWithLogger("standalone", uniLog, nil)
	require.NoError(t, err)
	ac.SetLogger(uniLog)

	nm := conn_manager.NewNetworkManager(ac, uniLog)
	mc, err := nm.ConnectCapability("echo_peer", conn_manager.ModeBlocking)
	require.NoError(t, err)
	_, err = mc.Write([]byte("UNILOG_SOC_PING"))
	require.NoError(t, err)
	reply, err := mc.Receive()
	require.NoError(t, err)
	require.Equal(t, "UNILOG_SOC_PING", string(reply))

	lm := toolbox_lifecycle.NewManagerWithLogger(uniLog)
	lm.Register("unilog-soc-cleanup", func() error { return nil })

	// 3. Tear down every foundation component — caller-owned uniLog must stay alive and unmutated
	require.NoError(t, mc.Close())
	require.NoError(t, <-echoDone)
	require.NoError(t, echoSrv.Close())
	lm.ExecuteCleanups()
	require.NoError(t, ac.Close())

	// 4. Verify 0-arg literal '%' safety, SetCallerSkip(2) attribution, and LogWithCaller module fallback
	postCloseMsg := "unilog drop-in 95% nominal — post-close alive"
	infoFn := uniLog.Info
	infoFn(postCloseMsg)
	uniLog.LogWithCaller(unilog_utils.LevelWarning, "polyglot caller fallback", "worker.py", "88", "dispatch", "")

	records := uniSink.snapshot()
	require.NotEmpty(t, records)

	var sawPostClose, sawLogon, sawLogout, sawCallerFallback bool
	for _, r := range records {
		require.NotEqual(t, "logger_handler.go", r.Filename, "SetCallerSkip(2) leaked facade frame for %q", r.Message)
		require.Contains(t, r.Message, "[meta: mission_id=RC-009 mod=soc-dropin]")
		if r.Message == "unilog drop-in 95% nominal — post-close alive [meta: mission_id=RC-009 mod=soc-dropin]" {
			sawPostClose = true
			require.Equal(t, "universal_logger_dropin_test.go", r.Filename)
			require.NotEqual(t, "0", r.LineNumber)
		}
		if r.Level == flex_models.LevelLogon && strings.Contains(r.Message, "connected") {
			sawLogon = true
		}
		if r.Level == flex_models.LevelLogout && (strings.Contains(r.Message, "Closed session") || strings.Contains(r.Message, "disconnected")) {
			sawLogout = true
		}
		if r.Filename == "worker.py" && r.LineNumber == "88" && r.Module == "soc-dropin" {
			sawCallerFallback = true
		}
	}
	require.True(t, sawPostClose, "expected post-close 0-arg literal-% message attributed to test caller")
	require.True(t, sawLogon, "expected LOGON checkpoint from foundation components with UniLog metadata")
	require.True(t, sawLogout, "expected LOGOUT checkpoint from foundation components with UniLog metadata")
	require.True(t, sawCallerFallback, "expected LogWithCaller module fallback from UniLog metadata")
}

// -----------------------------------------------------------------------------

func TestUniversalLoggerDropIn_AppConfigFailoverLiveLevelSyncCapnpAlertsAndAntiRecursion(t *testing.T) {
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

	logSrv1 := startLogSrv("unilog-dropin-log-1")
	logSrv2 := startLogSrv("unilog-dropin-log-2")
	defer func() { _ = logSrv2.srv.Close() }()

	notifSrv, err := safesocket.CreateServerWithConfig("auto-hello:unilog-dropin-notif", "127.0.0.1:0", safesocket.SocketConfig{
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
	appEchoSrv, err := safesocket.CreateServerWithConfig("auto-hello:unilog-dropin-app-echo", "127.0.0.1:0", safesocket.SocketConfig{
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

	// 3. Boot AppConfig with local.unilog_dropin_svc.log_dir and initialize UniLog via InitWithOptionsE
	tmpDir := t.TempDir()
	customLogDir := filepath.Join(tmpDir, "unilog-appconfig-logs")
	yamlPath := filepath.Join(tmpDir, "standalone.yaml")
	yamlBody := fmt.Sprintf(`common:
  name: unilog-dropin-svc
  public_ip: "127.0.0.1"
local:
  unilog_dropin_svc:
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

	_, ul, err := unilog_bootstrap.InitWithOptionsE(unilog_bootstrap.BootstrapOptions{
		Name:             "unilog-dropin-svc",
		LoggerProfile:    "standard",
		InitialLogLevel:  unilog_interfaces.LevelInfo,
		UseLocalNotifier: false,
		AppConfig:        ac,
		Metadata:         map[string]string{"env": "rc-dropin"},
	})
	require.NoError(t, err)
	require.NotNil(t, ul)

	// Sibling session sharing the same AppConfig with local NotifQueue enabled
	_, localUL, err := unilog_bootstrap.InitWithOptionsE(unilog_bootstrap.BootstrapOptions{
		Name:             "unilog-dropin-local-notif",
		LoggerProfile:    "devel",
		InitialLogLevel:  unilog_interfaces.LevelInfo,
		UseLocalNotifier: true,
		AppConfig:        ac,
		Metadata:         map[string]string{"env": "rc-dropin"},
	})
	require.NoError(t, err)
	require.NotNil(t, localUL)
	defer localUL.Close()

	// Observe live level transitions via SetOnLevelChange
	var observedLevel atomic.Int32
	if concreteUL, ok := ul.(*unilog_logger.UniLog); ok {
		concreteUL.SetOnLevelChange(func(lvl unilog_utils.Level) {
			observedLevel.Store(int32(lvl))
		})
	}

	// Inject UniLog directly into AppConfig & NetworkManager (anti-recursion proof)
	ac.SetLogger(ul)
	appNM := conn_manager.NewNetworkManager(ac, ul)
	appConn, err := appNM.ConnectCapability("app_echo", conn_manager.ModeBlocking)
	require.NoError(t, err)

	for i := 0; i < frameCount; i++ {
		want := fmt.Sprintf("UNILOG_DROPIN_PAYLOAD_%03d", i)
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

	// Verify pre-failover delivery and zero hot-path log amplification
	ul.Info("pre-failover-unilog-sentinel")
	deadline1 := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline1) {
		logSrv1.mu.Lock()
		joined := strings.Join(logSrv1.logs, "\n")
		logSrv1.mu.Unlock()
		if strings.Contains(joined, "pre-failover-unilog-sentinel") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.Less(t, logSrv1.frames.Load(), int64(40), "unexpected log amplification on 100 transfers + 100 config reads")

	// 4. Exercise live strict logger.level hot-reload (valid ERROR applied, invalid WARN rejected)
	_, err = ac.Config.SetLocalOnly(map[string]map[string]string{
		"logger": {"level": "ERROR"},
	})
	require.NoError(t, err)
	require.Equal(t, unilog_interfaces.LevelError, ul.GetLevel())
	require.Equal(t, int32(unilog_interfaces.LevelError), observedLevel.Load())

	_, err = ac.Config.SetLocalOnly(map[string]map[string]string{
		"logger": {"level": "WARN"},
	})
	require.NoError(t, err)
	require.Equal(t, unilog_interfaces.LevelError, ul.GetLevel(), "non-canonical WARN alias must be rejected")

	// Suppressed INFO must not reach disk or wire
	ul.Info("suppressed-info-after-error-threshold")

	// 5. Shut down logSrv1 and migrate LiveConfig to logSrv2 without restarting UniLog
	require.NoError(t, logSrv1.srv.Close())
	_, err = ac.Config.SetLocalOnly(map[string]map[string]string{
		"log_server": {
			"ip":   logSrv2.host,
			"port": logSrv2.port,
		},
	})
	require.NoError(t, err)

	deadline2 := time.Now().Add(3 * time.Second)
	sawMigrated := false
	for time.Now().Before(deadline2) && !sawMigrated {
		ul.Error("post-failover-unilog-sentinel")
		time.Sleep(80 * time.Millisecond)
		logSrv2.mu.Lock()
		joined2 := strings.Join(logSrv2.logs, "\n")
		logSrv2.mu.Unlock()
		if strings.Contains(joined2, "error:post-failover-unilog-sentinel [meta: env=rc-dropin]") {
			sawMigrated = true
		}
	}
	require.True(t, sawMigrated, "UniLog must migrate to logSrv2 via AppConfig LiveConfig with metadata intact")

	// Verify BOTH remote Cap'n Proto NotifierMsg alert AND local NotifQueue delivery on sibling session
	select {
	case alert := <-notifCh:
		require.Equal(t, "ERROR:post-failover-unilog-sentinel [meta: env=rc-dropin]", alert)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for independent Cap'n Proto NotifierMsg alert on notifSrv")
	}

	localUL.Error("local-notif-unilog-sentinel")
	localQueue := localUL.GetNotifQueue()
	require.NotNil(t, localQueue)
	select {
	case localAlert := <-localQueue:
		require.NotNil(t, localAlert)
		require.Equal(t, "ERROR", localAlert.Level)
		require.Contains(t, localAlert.Message, "local-notif-unilog-sentinel")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for local NotifQueue alert from UniLog")
	}

	ul.Close()

	// 6. Verify AppConfig-propagated local.unilog_dropin_svc.log_dir file contents
	expectedLogFile := filepath.Join(customLogDir, "unilog-dropin-svc.log")
	rawFile, err := os.ReadFile(expectedLogFile)
	require.NoError(t, err)
	fileContent := string(rawFile)
	require.Contains(t, fileContent, "pre-failover-unilog-sentinel [meta: env=rc-dropin]")
	require.Contains(t, fileContent, "post-failover-unilog-sentinel [meta: env=rc-dropin]")
	require.NotContains(t, fileContent, "suppressed-info-after-error-threshold")
}
