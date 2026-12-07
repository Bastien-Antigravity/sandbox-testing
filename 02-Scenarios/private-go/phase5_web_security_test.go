package privatescenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Private fleet Phase 5 web-interface security verification suite validating
// HTTP M2M auth, OpenMFE SSRF allowlists, Google OIDC PKCE + RS256 JWKS,
// viewer vs admin RBAC enforcement, and web-interface db_browser_reader verify-full DSN.
//
// DATA FLOW:
// 1. Mounts web-interface BuildMainHTTPHandler and OIDCManager in-process.
// 2. Executes unauthenticated/SSRF/intruder/viewer adversarial requests and verifies denials.
//
// KEY PARAMETERS:
// - TestPhase5WebInterfaceSecurity: End-to-end web-interface security scenario suite.
// =============================================================================

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	distributed_config "github.com/Bastien-Antigravity/distributed-config"
	dcore "github.com/Bastien-Antigravity/distributed-config/src/core"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
	web_auth "github.com/Bastien-Antigravity/web-interface/src/auth"
	web_mfe "github.com/Bastien-Antigravity/web-interface/src/mfe"
	web_pg "github.com/Bastien-Antigravity/web-interface/src/postgres_browser"
	web_server "github.com/Bastien-Antigravity/web-interface/src/server"

	"github.com/alexedwards/scs/v2"
)

// -----------------------------------------------------------------------------

type phase5WebNoopLogger struct {
	unilog_interfaces.Logger
}

func (l *phase5WebNoopLogger) Debug(format string, args ...any)    {}
func (l *phase5WebNoopLogger) Info(format string, args ...any)     {}
func (l *phase5WebNoopLogger) Warning(format string, args ...any)  {}
func (l *phase5WebNoopLogger) Error(format string, args ...any)    {}
func (l *phase5WebNoopLogger) Critical(format string, args ...any) {}
func (l *phase5WebNoopLogger) Close()                              {}

type phase5WebRoundTripFunc func(*http.Request) (*http.Response, error)

func (f phase5WebRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func signPhase5WebJWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]interface{}) string {
	t.Helper()
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	claimsBytes, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign RS256 JWT: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// -----------------------------------------------------------------------------

func TestPhase5WebInterfaceSecurity(t *testing.T) {
	// 1. HTTP M2M Auth + OpenMFE SSRF allowlist enforcement
	t.Run("HTTP_M2M_Auth_And_OpenMFE_SSRF_Allowlist_Enforcement", func(t *testing.T) {
		appCfg := &toolbox_config.AppConfig{
			Config: &distributed_config.Config{
				Config: &dcore.Config{
					Capabilities: map[string]interface{}{
						"rag_engine": map[string]interface{}{"ip": "100.64.0.25", "port": "8090"},
					},
				},
			},
			Local: map[string]interface{}{
				"web_interface": map[string]interface{}{
					"m2m_token": "fleet-m2m-secret-token",
				},
			},
		}

		noopLog := &phase5WebNoopLogger{}
		reg := web_mfe.NewRegistry(filepath.Join(t.TempDir(), "mfe.json"), noopLog)
		reg.SetAppConfig(appCfg)
		reg.SetAllowedPublicHost("100.64.0.25")
		reg.SetStrictMFEAllowlist(true)

		sessMgr := scs.New()
		handler := web_server.BuildMainHTTPHandler(appCfg, noopLog, reg, sessMgr)

		validBody := `{"name":"rag-remote","tag":"rag-remote-mfe","url":"http://100.64.0.25:8090/mfe.js"}`
		ssrfBody := `{"name":"ssrf-probe","tag":"ssrf-probe-mfe","url":"http://169.254.169.254/latest/meta-data"}`
		evilBody := `{"name":"evil-host","tag":"evil-host-mfe","url":"https://evil.attacker.io/mfe.js"}`

		reqUnauthGet := httptest.NewRequest(http.MethodGet, "/api/v1/contracts", nil)
		reqUnauthGet.RemoteAddr = "100.64.0.25:44555"
		recUnauthGet := httptest.NewRecorder()
		handler.ServeHTTP(recUnauthGet, reqUnauthGet)
		if recUnauthGet.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthenticated remote GET /api/v1/contracts, got %d", recUnauthGet.Code)
		}

		reqUnauth := httptest.NewRequest(http.MethodPost, "/api/v1/register", strings.NewReader(validBody))
		reqUnauth.RemoteAddr = "100.64.0.25:44556"
		recUnauth := httptest.NewRecorder()
		handler.ServeHTTP(recUnauth, reqUnauth)
		if recUnauth.Code != http.StatusUnauthorized && recUnauth.Code != http.StatusForbidden {
			t.Fatalf("expected 401/403 for unauthenticated remote POST /api/v1/register, got %d", recUnauth.Code)
		}

		reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/register", strings.NewReader(validBody))
		reqOK.RemoteAddr = "100.64.0.25:44556"
		reqOK.Header.Set("Authorization", "Bearer fleet-m2m-secret-token")
		recOK := httptest.NewRecorder()
		handler.ServeHTTP(recOK, reqOK)
		if recOK.Code != http.StatusOK && recOK.Code != http.StatusCreated {
			t.Fatalf("expected 200/201 for allowlisted Machine B registration, got %d: %s", recOK.Code, recOK.Body.String())
		}

		for _, payload := range []string{ssrfBody, evilBody} {
			reqSSRF := httptest.NewRequest(http.MethodPost, "/api/v1/register", strings.NewReader(payload))
			reqSSRF.RemoteAddr = "100.64.0.25:44557"
			reqSSRF.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "rag-engine"}}}}
			recSSRF := httptest.NewRecorder()
			handler.ServeHTTP(recSSRF, reqSSRF)
			if recSSRF.Code != http.StatusBadRequest && recSSRF.Code != http.StatusForbidden {
				t.Fatalf("expected SSRF/external URL rejection (400/403) for %s, got %d", payload, recSSRF.Code)
			}
		}
	})

	// 2. Google OIDC + PKCE + RS256 JWKS verification & viewer vs admin RBAC enforcement
	t.Run("GoogleOIDC_PKCE_JWKS_And_RBAC_ViewerVsAdmin", func(t *testing.T) {
		issuer := "https://mock-google-oidc.local"
		privKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate OIDC signing key: %v", err)
		}
		var nextClaims map[string]interface{}
		var expectedChallenge string

		idpMux := http.NewServeMux()
		idpMux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":                 issuer,
				"authorization_endpoint": issuer + "/authorize",
				"token_endpoint":         issuer + "/token",
				"jwks_uri":               issuer + "/jwks",
			})
		})
		idpMux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
			eBytes := big.NewInt(int64(privKey.PublicKey.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"keys": []map[string]string{{
					"kty": "RSA",
					"kid": "phase5-kid",
					"alg": "RS256",
					"use": "sig",
					"n":   base64.RawURLEncoding.EncodeToString(privKey.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(eBytes),
				}},
			})
		})
		idpMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			digest := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(digest[:]) != expectedChallenge {
				http.Error(w, "pkce mismatch", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "tok",
				"id_token":     signPhase5WebJWT(t, privKey, "phase5-kid", nextClaims),
			})
		})

		oidcClient := &http.Client{
			Transport: phase5WebRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				idpMux.ServeHTTP(rec, req)
				return rec.Result(), nil
			}),
		}
		oidcMgr := web_auth.NewOIDCManager(oidcClient)
		authCfg := &web_auth.AuthConfig{
			Google: web_auth.GoogleOIDCSettings{
				ClientID:     "phase5-client",
				ClientSecret: "phase5-secret",
				RedirectURL:  "https://fleet.local/auth/google/callback",
				IssuerURL:    issuer,
			},
			AllowedEmails: map[string]string{
				"viewer@company.ch": web_auth.RoleViewer,
				"ops@company.ch":    web_auth.RoleAdmin,
			},
		}

		runLogin := func(email string) (*web_auth.VerifiedIdentity, error) {
			startReq := httptest.NewRequest(http.MethodGet, "https://fleet.local/auth/google/login", nil)
			startRec := httptest.NewRecorder()
			if err := oidcMgr.StartLogin(startRec, startReq, authCfg, nil); err != nil {
				t.Fatalf("StartLogin failed: %v", err)
			}
			loc, err := url.Parse(startRec.Header().Get("Location"))
			if err != nil {
				t.Fatalf("parse auth redirect: %v", err)
			}
			expectedChallenge = loc.Query().Get("code_challenge")
			nextClaims = map[string]interface{}{
				"iss":            issuer,
				"sub":            "sub-" + email,
				"aud":            "phase5-client",
				"exp":            time.Now().Add(5 * time.Minute).Unix(),
				"iat":            time.Now().Unix(),
				"nonce":          loc.Query().Get("nonce"),
				"email":          email,
				"email_verified": true,
				"name":           email,
			}
			cbURL := fmt.Sprintf("https://fleet.local/auth/google/callback?code=auth-code&state=%s", url.QueryEscape(loc.Query().Get("state")))
			cbReq := httptest.NewRequest(http.MethodGet, cbURL, nil)
			for _, c := range startRec.Result().Cookies() {
				cbReq.AddCookie(c)
			}
			cbRec := httptest.NewRecorder()
			id, _, cbErr := oidcMgr.CompleteLogin(cbRec, cbReq, authCfg, nil)
			return id, cbErr
		}

		if _, err := runLogin("intruder@evil.com"); err == nil {
			t.Fatal("expected non-allowlisted intruder@evil.com to be rejected")
		}

		viewerID, err := runLogin("viewer@company.ch")
		if err != nil || viewerID.Role != web_auth.RoleViewer {
			t.Fatalf("expected viewer login with RoleViewer, got id=%+v err=%v", viewerID, err)
		}
		adminID, err := runLogin("ops@company.ch")
		if err != nil || adminID.Role != web_auth.RoleAdmin {
			t.Fatalf("expected admin login with RoleAdmin, got id=%+v err=%v", adminID, err)
		}

		sm := scs.New()
		okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		protected := sm.LoadAndSave(web_auth.EnforceRBACMiddleware(okHandler, sm))

		execAsRole := func(role, method, path string) int {
			seedCtx, err := sm.Load(context.Background(), "")
			if err != nil {
				t.Fatalf("load session: %v", err)
			}
			sm.Put(seedCtx, "user_id", 1)
			sm.Put(seedCtx, "role", role)
			tok, _, err := sm.Commit(seedCtx)
			if err != nil {
				t.Fatalf("commit session: %v", err)
			}
			req := httptest.NewRequest(method, path, nil)
			req.AddCookie(&http.Cookie{Name: sm.Cookie.Name, Value: tok})
			rec := httptest.NewRecorder()
			protected.ServeHTTP(rec, req)
			return rec.Code
		}

		if code := execAsRole(viewerID.Role, http.MethodGet, "/api/v1/status"); code != http.StatusOK {
			t.Fatalf("expected viewer GET /api/v1/status -> 200, got %d", code)
		}
		if code := execAsRole(viewerID.Role, http.MethodGet, "/SecretEncryption"); code != http.StatusForbidden {
			t.Fatalf("expected viewer GET /SecretEncryption -> 403, got %d", code)
		}
		if code := execAsRole(viewerID.Role, http.MethodPost, "/api/v1/watchdog/restart"); code != http.StatusForbidden {
			t.Fatalf("expected viewer POST /api/v1/watchdog/restart -> 403, got %d", code)
		}
		if code := execAsRole(adminID.Role, http.MethodPost, "/api/v1/watchdog/restart"); code != http.StatusOK {
			t.Fatalf("expected admin POST /api/v1/watchdog/restart -> 200, got %d", code)
		}
	})

	// 3. web-interface TimescaleDB db_browser_reader verify-full DSN
	t.Run("WebInterface_DBBrowserReader_VerifyFullDSN", func(t *testing.T) {
		browserDSN := (web_pg.DBConfig{
			IP:          "timescale-db",
			Port:        5432,
			User:        "db_browser_reader",
			Password:    "reader_pw",
			DBName:      "obsidiandb",
			SSLMode:     "verify-full",
			SSLRootCert: "/etc/bastien/tls/ca.crt",
			SSLCertFile: "/etc/bastien/tls/web-interface.crt",
			SSLKeyFile:  "/etc/bastien/tls/web-interface.key",
		}).FormatDSN("")
		if !strings.Contains(browserDSN, "sslmode=verify-full") || !strings.Contains(browserDSN, "db_browser_reader") {
			t.Fatalf("expected db_browser_reader verify-full DSN, got %s", browserDSN)
		}
	})
}
