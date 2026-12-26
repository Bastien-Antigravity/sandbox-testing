package privatescenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Verifies Docker mode web-interface.yaml slice compatibility with web-interface
// AuthConfig and /login HTML rendering across local Docker break-glass, Google OIDC,
// and production fail-closed configurations.
//
// DATA FLOW:
// 1. Loads docker-deployment/modes/docker/config/services/web-interface.yaml via AppConfig.
// 2. Evaluates auth.LoadAuthConfig and executes GET /login against web-interface router.
// 3. Asserts interactive sign-in controls (or explicit diagnostic notice) always render.
//
// KEY PARAMETERS:
// - WB_ALLOW_LOCAL_FALLBACK / WB_GOOGLE_CLIENT_ID / WB_GOOGLE_CLIENT_SECRET.
// =============================================================================

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	web_auth "github.com/Bastien-Antigravity/web-interface/src/auth"
	web_router "github.com/Bastien-Antigravity/web-interface/src/router"

	"github.com/alexedwards/scs/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

func TestScenario_DockerWebInterfaceSliceLoginParity(t *testing.T) {
	cwd, err := os.Getwd()
	require.NoError(t, err)

	wsRoot, err := filepath.Abs(filepath.Join(cwd, "..", "..", ".."))
	require.NoError(t, err)

	slicePath := filepath.Join(wsRoot, "docker-deployment", "modes", "docker", "config", "services", "web-interface.yaml")
	webRepoDir := filepath.Join(wsRoot, "web-interface")
	if _, err := os.Stat(slicePath); err != nil {
		t.Skipf("Sibling docker-deployment slice unavailable (%s); skipping", slicePath)
	}
	if _, err := os.Stat(filepath.Join(webRepoDir, "web", "templates", "login.html")); err != nil {
		t.Skipf("Sibling web-interface templates unavailable (%s); skipping", webRepoDir)
	}

	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(webRepoDir))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	t.Run("LocalDockerModeEnablesInteractiveLoginForm", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", slicePath)
		t.Setenv("SHARED_CONFIG_PATH", "")
		t.Setenv("WB_ALLOW_LOCAL_FALLBACK", "true")
		t.Setenv("WB_GOOGLE_CLIENT_ID", "")
		t.Setenv("WB_GOOGLE_CLIENT_SECRET", "")

		appCfg, loadErr := toolbox_config.LoadConfig("standalone", nil)
		require.NoError(t, loadErr)

		authCfg := web_auth.LoadAuthConfig(appCfg)
		assert.False(t, authCfg.GoogleEnabled())
		assert.True(t, authCfg.AllowLocalAdminFallback)

		sm := scs.New()
		mux := http.NewServeMux()
		web_router.RegisterRoutes(mux, &privateScenarioMockLogger{}, appCfg, sm)

		rr := httptest.NewRecorder()
		sm.LoadAndSave(mux).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/login", nil))
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), `action="/login-post"`)
	})

	t.Run("GoogleOIDCModeShowsGoogleSignInButton", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", slicePath)
		t.Setenv("SHARED_CONFIG_PATH", "")
		t.Setenv("WB_ALLOW_LOCAL_FALLBACK", "false")
		t.Setenv("WB_GOOGLE_CLIENT_ID", "docker-test-client.apps.googleusercontent.com")
		t.Setenv("WB_GOOGLE_CLIENT_SECRET", "docker-test-secret")
		t.Setenv("WB_ALLOWED_EMAILS", "admin@example.com")

		appCfg, loadErr := toolbox_config.LoadConfig("standalone", nil)
		require.NoError(t, loadErr)

		authCfg := web_auth.LoadAuthConfig(appCfg)
		assert.True(t, authCfg.GoogleEnabled())

		sm := scs.New()
		mux := http.NewServeMux()
		web_router.RegisterRoutes(mux, &privateScenarioMockLogger{}, appCfg, sm)

		rr := httptest.NewRecorder()
		sm.LoadAndSave(mux).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/login", nil))
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), "/auth/google/login")
		assert.Contains(t, rr.Body.String(), "Sign in with Google")
	})

	t.Run("ProductionFailClosedShowsExplicitNoticeNotEmptyCard", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", slicePath)
		t.Setenv("SHARED_CONFIG_PATH", "")
		t.Setenv("WB_ALLOW_LOCAL_FALLBACK", "false")
		t.Setenv("WB_GOOGLE_CLIENT_ID", "")
		t.Setenv("WB_GOOGLE_CLIENT_SECRET", "")

		appCfg, loadErr := toolbox_config.LoadConfig("standalone", nil)
		require.NoError(t, loadErr)

		sm := scs.New()
		mux := http.NewServeMux()
		web_router.RegisterRoutes(mux, &privateScenarioMockLogger{}, appCfg, sm)

		rr := httptest.NewRecorder()
		sm.LoadAndSave(mux).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/login", nil))
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), "No sign-in provider is active on this node")
	})
}
