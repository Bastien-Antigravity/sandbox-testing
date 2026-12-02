package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository Phase 1 hardening integration scenarios verifying:
// 1. Universal Logger non-destructive Flush() draining Flexible Logger AsyncSink
//    to RollingFileWriter while keeping the logger operational afterwards.
// 2. Web Interface reverse proxy (/api/v1/config/set) stripping untrusted browser
//    Origin headers and injecting configured capability Bearer tokens.
//
// DATA FLOW:
// 1. Subtest 1 wires RollingFileWriter -> WriterSink -> AsyncSink -> LogEngine -> UniLog,
//    emits burst records, calls Flush(), verifies file durability, and logs again.
// 2. Subtest 2 spins up an httptest config_server enforcing Origin absence and Bearer auth,
//    loads a temporary AppConfig YAML, mounts router.RegisterDynamicRoutes, and proxies POST.
//
// KEY PARAMETERS:
// - secret-phase1-token: Ephemeral test token configured for config_server capability.
// =============================================================================

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flex_engine "github.com/Bastien-Antigravity/flexible-logger/src/engine"
	flex_factory "github.com/Bastien-Antigravity/flexible-logger/src/factory"
	flex_models "github.com/Bastien-Antigravity/flexible-logger/src/models"
	flex_serializers "github.com/Bastien-Antigravity/flexible-logger/src/serializers"
	flex_sink "github.com/Bastien-Antigravity/flexible-logger/src/sink"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	unilog_logger "github.com/Bastien-Antigravity/universal-logger/src/logger"
	"github.com/Bastien-Antigravity/web-interface/src/router"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

func TestPhase1Hardening(t *testing.T) {
	t.Run("UniLogFlushDrainsAsyncFileSinkWithoutClosing", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "phase1_flush_scenario.log")
		rfw, err := flex_sink.NewRollingFileWriter(logPath, 1024*1024, 2)
		require.NoError(t, err)

		ws := flex_sink.NewWriterSink(rfw, flex_serializers.NewTextSerializer())
		asyncSink := flex_sink.NewAsyncSink(ws, 256)
		flexEngine := flex_factory.CreateLogEngine("phase1-scenario", flex_models.LevelInfo, asyncSink, false, 0).(*flex_engine.LogEngine)

		ulog := unilog_logger.NewUniLog(flexEngine)
		defer ulog.Close()

		for i := 0; i < 50; i++ {
			ulog.Info("phase1-burst-%02d", i)
		}
		require.NoError(t, ulog.Flush())

		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		content := string(raw)
		for i := 0; i < 50; i++ {
			require.Contains(t, content, fmt.Sprintf("phase1-burst-%02d", i))
		}

		// Logger must remain active after non-destructive Flush()
		ulog.Info("phase1-after-flush")
		require.NoError(t, ulog.Flush())

		rawAfter, err := os.ReadFile(logPath)
		require.NoError(t, err)
		require.Contains(t, string(rawAfter), "phase1-after-flush")
	})

	t.Run("WebInterfaceProxyStripsOriginAndInjectsBearerToken", func(t *testing.T) {
		const expectedToken = "secret-phase1-token"

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Origin") != "" {
				http.Error(w, "untrusted forwarded origin", http.StatusForbidden)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+expectedToken {
				http.Error(w, "missing or invalid bearer token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		defer upstream.Close()

		parsed, err := url.Parse(upstream.URL)
		require.NoError(t, err)
		host, port, err := net.SplitHostPort(parsed.Host)
		require.NoError(t, err)

		yamlPath := filepath.Join(t.TempDir(), "phase1_proxy_config.yaml")
		yamlContent := fmt.Sprintf(`common:
  name: common
  common_file_path: ""
  public_key: ""
  reset: false
  public_ip: 127.0.0.1
local:
  log_level: INFO
capabilities:
  web_interface:
    ip: 127.0.0.1
    port: "5000"
  config_server:
    ip: %s
    port: "3306"
    rest_port: "%s"
    api_token: "%s"
`, host, port, expectedToken)
		require.NoError(t, os.WriteFile(yamlPath, []byte(yamlContent), 0o600))
		t.Setenv("CONFIG_PATH", yamlPath)

		appConfig, err := toolbox_config.LoadConfig("standalone", nil)
		require.NoError(t, err)

		noopSink := flex_sink.NewWriterSink(os.NewFile(0, os.DevNull), flex_serializers.NewTextSerializer())
		flexEngine := flex_factory.CreateLogEngine("web-proxy-scenario", flex_models.LevelError, noopSink, false, 0)
		proxyLogger := unilog_logger.NewUniLog(flexEngine)
		defer proxyLogger.Close()

		mux := http.NewServeMux()
		router.RegisterDynamicRoutes(mux, proxyLogger, appConfig, nil)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/v1/config/set",
			strings.NewReader(`{"section":"app","key":"k","value":"v"}`),
		)
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "application/json")

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{"status":"ok"}`, rec.Body.String())
	})
}
