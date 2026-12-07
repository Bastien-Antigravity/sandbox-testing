package privatescenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Verifies web-interface zero-knowledge boundary by asserting /api/v1/toolbox/decrypt
// is permanently absent (HTTP 404).
//
// DATA FLOW:
// 1. Mounts web-interface RegisterDynamicRoutes on an isolated ServeMux.
// 2. Dispatches POST /api/v1/toolbox/decrypt and asserts 404 Not Found.
//
// KEY PARAMETERS:
// - None (In-process HTTP boundary test).
// =============================================================================

import (
	"net/http"
	"net/http/httptest"
	"testing"

	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
	web_router "github.com/Bastien-Antigravity/web-interface/src/router"

	"github.com/alexedwards/scs/v2"
	"github.com/stretchr/testify/assert"
)

// -----------------------------------------------------------------------------

type privateScenarioMockLogger struct{}

func (m *privateScenarioMockLogger) Debug(format string, args ...any)    {}
func (m *privateScenarioMockLogger) Info(format string, args ...any)     {}
func (m *privateScenarioMockLogger) Warning(format string, args ...any)  {}
func (m *privateScenarioMockLogger) Error(format string, args ...any)    {}
func (m *privateScenarioMockLogger) Critical(format string, args ...any) {}
func (m *privateScenarioMockLogger) Stream(format string, args ...any)   {}
func (m *privateScenarioMockLogger) Logon(format string, args ...any)    {}
func (m *privateScenarioMockLogger) Logout(format string, args ...any)   {}
func (m *privateScenarioMockLogger) Trade(format string, args ...any)    {}
func (m *privateScenarioMockLogger) Schedule(format string, args ...any) {}
func (m *privateScenarioMockLogger) Report(format string, args ...any)   {}
func (m *privateScenarioMockLogger) GetNotifQueue() <-chan *unilog_interfaces.NotifMessage {
	return nil
}
func (m *privateScenarioMockLogger) SetLocalNotifQueue(notifChan chan *unilog_interfaces.NotifMessage) {
}
func (m *privateScenarioMockLogger) Log(level unilog_interfaces.Level, format string, args ...any) {}
func (m *privateScenarioMockLogger) SetLevel(level unilog_interfaces.Level)                        {}
func (m *privateScenarioMockLogger) GetLevel() unilog_interfaces.Level {
	return unilog_interfaces.LevelInfo
}
func (m *privateScenarioMockLogger) SetCallerSkip(skip int) {}
func (m *privateScenarioMockLogger) LogWithCaller(level unilog_interfaces.Level, msg, file, line, function, module string) {
}
func (m *privateScenarioMockLogger) SetMetadata(metadata map[string]string) {}
func (m *privateScenarioMockLogger) AddMetadata(key, value string)          {}
func (m *privateScenarioMockLogger) GetMetadata() map[string]string         { return nil }
func (m *privateScenarioMockLogger) Close()                                 {}

// -----------------------------------------------------------------------------

func TestScenario_WebInterfaceZeroKnowledgeRemoval(t *testing.T) {
	mux := http.NewServeMux()
	logger := &privateScenarioMockLogger{}
	sessionManager := scs.New()

	web_router.RegisterDynamicRoutes(mux, logger, nil, sessionManager)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/toolbox/decrypt", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code, "Web interface must return 404 for /api/v1/toolbox/decrypt")
}
