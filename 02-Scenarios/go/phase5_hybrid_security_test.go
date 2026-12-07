package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository Phase 5 Hybrid Distributed Security verification suite
// validating zero-trust multi-host isolation across SafeSocket auto-hello mTLS,
// live NATS verify_and_map role subject ACLs, scoped per-service RSA keys and
// Machine B node-bundle generation, web-interface M2M auth + OpenMFE SSRF
// allowlists, Google OIDC + PKCE + RBAC, and TimescaleDB verify-full + SQL roles.
// External boundary failure policy: Fail-Fast test assertions with bounded timeouts.
//
// DATA FLOW:
// 1. Mints ephemeral Fleet Root CA + rogue CA + per-service SPIFFE leaf certs.
// 2. Exercises live SafeSocket auto-hello server & live nats-server subprocess.
// 3. Exercises node_bundle.py, distributed-config secret isolation, web-interface
//    OIDC/RBAC/M2M/MFE guards, and TimescaleDB verify-full + least-privilege roles.
//
// KEY PARAMETERS:
// - TestPhase5HybridSecurity: End-to-end adversarial multi-host security suite.
// =============================================================================

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	distributed_config "github.com/Bastien-Antigravity/distributed-config"
	dcore "github.com/Bastien-Antigravity/distributed-config/src/core"
	dsecret "github.com/Bastien-Antigravity/distributed-config/src/secret"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	"github.com/Bastien-Antigravity/watchdog-agent/src/shipper"

	"github.com/nats-io/nats.go"
	"gopkg.in/yaml.v3"
)

// -----------------------------------------------------------------------------

type phase5TestCA struct {
	cert     *x509.Certificate
	key      *rsa.PrivateKey
	certPath string
}

func generatePhase5CA(t *testing.T, dir, cn string) *phase5TestCA {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"Bastien-Antigravity"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	certPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatalf("write CA cert: %v", err)
	}
	return &phase5TestCA{cert: cert, key: caKey, certPath: certPath}
}

func (ca *phase5TestCA) issueLeaf(t *testing.T, dir, slug string, serial int64) (string, string) {
	t.Helper()
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate leaf key for %s: %v", slug, err)
	}
	spiffeURI, _ := url.Parse("spiffe://bastien-antigravity/ns/obsidian-brain/sa/" + slug + "/node/node-b")
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject: pkix.Name{
			CommonName:   slug,
			Organization: []string{"Bastien-Antigravity"},
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.2")},
		DNSNames:              []string{"localhost", slug, strings.ReplaceAll(slug, "-", "_")},
		URIs:                  []*url.URL{spiffeURI},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &leafKey.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("sign leaf cert for %s: %v", slug, err)
	}
	certPath := filepath.Join(dir, slug+".crt")
	keyPath := filepath.Join(dir, slug+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatalf("write leaf cert %s: %v", certPath, err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(leafKey)}), 0o600); err != nil {
		t.Fatalf("write leaf key %s: %v", keyPath, err)
	}
	return certPath, keyPath
}

func (ca *phase5TestCA) issueLeafWithWindow(t *testing.T, dir, slug string, serial int64, notBefore, notAfter time.Time) (string, string) {
	t.Helper()
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate leaf key for %s: %v", slug, err)
	}
	spiffeURI, _ := url.Parse("spiffe://bastien-antigravity/ns/obsidian-brain/sa/" + slug + "/node/node-b")
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject: pkix.Name{
			CommonName:   slug,
			Organization: []string{"Bastien-Antigravity"},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.2")},
		DNSNames:              []string{"localhost", slug, strings.ReplaceAll(slug, "-", "_")},
		URIs:                  []*url.URL{spiffeURI},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &leafKey.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("sign leaf cert for %s: %v", slug, err)
	}
	certPath := filepath.Join(dir, fmt.Sprintf("%s-%d.crt", slug, serial))
	keyPath := filepath.Join(dir, fmt.Sprintf("%s-%d.key", slug, serial))
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatalf("write leaf cert %s: %v", certPath, err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(leafKey)}), 0o600); err != nil {
		t.Fatalf("write leaf key %s: %v", keyPath, err)
	}
	return certPath, keyPath
}

func allocateFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// -----------------------------------------------------------------------------

type phase5SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *phase5SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *phase5SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// -----------------------------------------------------------------------------

func TestPhase5HybridSecurity(t *testing.T) {
	wsRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve workspace root: %v", err)
	}

	// 1. SafeSocket auto-hello mTLS: valid identity succeeds, spoofed identity & rogue CA rejected
	t.Run("SafeSocket_AutoHello_mTLS_SpoofedIdentityAndWrongCARejected", func(t *testing.T) {
		fleetDir := t.TempDir()
		rogueDir := t.TempDir()

		fleetCA := generatePhase5CA(t, fleetDir, "Bastien-Antigravity Fleet Root CA")
		rogueCA := generatePhase5CA(t, rogueDir, "Rogue Untrusted CA")

		srvCert, srvKey := fleetCA.issueLeaf(t, fleetDir, "notif-server", 10)
		ragCert, ragKey := fleetCA.issueLeaf(t, fleetDir, "rag-engine", 11)
		rogueCert, rogueKey := rogueCA.issueLeaf(t, rogueDir, "rag-engine", 99)

		srv, err := safesocket.CreateServerWithConfig("auto-hello:notif-server", "127.0.0.1:0", safesocket.SocketConfig{
			CAFile:   fleetCA.certPath,
			CertFile: srvCert,
			KeyFile:  srvKey,
			TLSMode:  "auto",
		}, true)
		if err != nil {
			t.Fatalf("start auto-hello server: %v", err)
		}
		defer srv.Close()

		addr, err := srv.GetAddr()
		if err != nil {
			t.Fatalf("get server addr: %v", err)
		}

		// 1a. Valid mTLS client with matching CN/SPIFFE identity succeeds
		acceptRes := make(chan error, 1)
		go func() {
			conn, aErr := srv.Accept()
			if aErr != nil {
				acceptRes <- aErr
				return
			}
			defer conn.Close()
			msg, rErr := conn.ReadMessage()
			if rErr != nil {
				acceptRes <- rErr
				return
			}
			if string(msg) != "mtls-verified-ping" {
				acceptRes <- fmt.Errorf("unexpected payload %q", string(msg))
				return
			}
			acceptRes <- nil
		}()

		validClient, err := safesocket.CreateClientWithConfig("tls-hello:rag-engine", addr, safesocket.SocketConfig{
			CAFile:   fleetCA.certPath,
			CertFile: ragCert,
			KeyFile:  ragKey,
		}, true)
		if err != nil {
			t.Fatalf("valid mTLS client connect failed: %v", err)
		}
		if err := validClient.Send([]byte("mtls-verified-ping")); err != nil {
			_ = validClient.Close()
			t.Fatalf("valid mTLS client send failed: %v", err)
		}
		select {
		case err := <-acceptRes:
			if err != nil {
				t.Fatalf("server failed on valid mTLS client: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for valid mTLS client accept")
		}
		_ = validClient.Close()

		// 1b. Spoofed HelloMsg identity (rag-engine.crt claiming config-server) must be rejected
		spoofAccept := make(chan error, 1)
		go func() {
			conn, aErr := srv.Accept()
			if aErr != nil {
				spoofAccept <- aErr
				return
			}
			_ = conn.Close()
			spoofAccept <- nil
		}()
		spoofClient, spoofErr := safesocket.CreateClientWithConfig("tls-hello:config-server", addr, safesocket.SocketConfig{
			CAFile:   fleetCA.certPath,
			CertFile: ragCert,
			KeyFile:  ragKey,
		}, true)
		if spoofClient != nil {
			_ = spoofClient.Close()
		}
		select {
		case srvErr := <-spoofAccept:
			if srvErr == nil && spoofErr == nil {
				t.Fatal("expected spoofed tls-hello:config-server with rag-engine cert to be rejected")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for spoofed identity rejection")
		}

		// 1c. Rogue CA client certificate must fail TLS verification
		rogueAccept := make(chan error, 1)
		go func() {
			conn, aErr := srv.Accept()
			if aErr != nil {
				rogueAccept <- aErr
				return
			}
			_ = conn.Close()
			rogueAccept <- nil
		}()
		rogueClient, rogueErr := safesocket.CreateClientWithConfig("tls-hello:rag-engine", addr, safesocket.SocketConfig{
			CAFile:   fleetCA.certPath,
			CertFile: rogueCert,
			KeyFile:  rogueKey,
		}, true)
		if rogueClient != nil {
			_ = rogueClient.Close()
		}
		if rogueErr == nil {
			select {
			case srvErr := <-rogueAccept:
				if srvErr == nil {
					t.Fatal("expected rogue CA client certificate to be rejected")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for rogue CA rejection")
			}
		}
	})

	// 2. Live NATS broker --tlsverify + verify_and_map certificate-mapped role subject ACLs
	t.Run("NATS_Broker_TLS_VerifyAndMap_RoleSubjectACLs_LiveEnforcement", func(t *testing.T) {
		natsBin := filepath.Join(wsRoot, "docker-deployment", "bin", "nats-server")
		if _, statErr := os.Stat(natsBin); statErr != nil {
			var lookErr error
			natsBin, lookErr = exec.LookPath("nats-server")
			if lookErr != nil {
				t.Skip("nats-server binary not installed; skipping live broker ACL test")
			}
		}

		baseConfPath := filepath.Join(wsRoot, "docker-deployment", "modes", "docker", "config", "nats-server.conf")
		baseConfBytes, err := os.ReadFile(baseConfPath)
		if err != nil {
			t.Fatalf("read nats-server.conf: %v", err)
		}

		tlsDir := t.TempDir()
		rogueDir := t.TempDir()
		storeDir := t.TempDir()

		fleetCA := generatePhase5CA(t, tlsDir, "Bastien-Antigravity Fleet Root CA")
		rogueCA := generatePhase5CA(t, rogueDir, "Rogue Untrusted CA")

		_, _ = fleetCA.issueLeaf(t, tlsDir, "nats-server", 20)
		wdCert, wdKey := fleetCA.issueLeaf(t, tlsDir, "watchdog-agent", 21)
		wbCert, wbKey := fleetCA.issueLeaf(t, tlsDir, "web-interface", 22)
		saCert, saKey := fleetCA.issueLeaf(t, tlsDir, "squad-agent", 23)
		ragCert, ragKey := fleetCA.issueLeaf(t, tlsDir, "rag-engine", 24)
		rogueCert, rogueKey := rogueCA.issueLeaf(t, rogueDir, "watchdog-agent", 98)

		natsPort := allocateFreeTCPPort(t)
		httpPort := allocateFreeTCPPort(t)

		rendered := string(baseConfBytes)
		rendered = strings.ReplaceAll(rendered, "port: 4222", fmt.Sprintf("listen: \"127.0.0.1:%d\"", natsPort))
		rendered = strings.ReplaceAll(rendered, "http_port: 8222", fmt.Sprintf("http: \"127.0.0.1:%d\"", httpPort))
		rendered = strings.ReplaceAll(rendered, `store_dir: "/data/jetstream"`, fmt.Sprintf(`store_dir: "%s"`, filepath.ToSlash(storeDir)))
		rendered = strings.ReplaceAll(rendered, "/etc/bastien/tls", filepath.ToSlash(tlsDir))

		tmpConf := filepath.Join(tlsDir, "nats-test.conf")
		if err := os.WriteFile(tmpConf, []byte(rendered), 0o600); err != nil {
			t.Fatalf("write temp nats conf: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var serverLogs phase5SyncBuffer
		cmd := exec.CommandContext(ctx, natsBin, "-c", tmpConf)
		cmd.Stdout = &serverLogs
		cmd.Stderr = &serverLogs
		if err := cmd.Start(); err != nil {
			t.Fatalf("start nats-server: %v", err)
		}
		t.Cleanup(func() {
			cancel()
			_ = cmd.Wait()
		})

		// Wait for NATS monitoring healthz on loopback
		healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", httpPort)
		ready := false
		for i := 0; i < 40; i++ {
			resp, hErr := http.Get(healthURL)
			if hErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ready = true
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !ready {
			t.Fatalf("nats-server failed to become ready on %s:\n%s", healthURL, serverLogs.String())
		}

		tlsURL := fmt.Sprintf("tls://127.0.0.1:%d", natsPort)
		plainURL := fmt.Sprintf("nats://127.0.0.1:%d", natsPort)

		// 2a. Plaintext client must be rejected
		if nc, err := nats.Connect(plainURL, nats.Timeout(1*time.Second), nats.NoReconnect()); err == nil {
			nc.Close()
			t.Fatal("expected plaintext NATS client to be rejected by --tlsverify broker")
		}

		// 2b. Rogue CA client cert must be rejected
		if nc, err := nats.Connect(
			tlsURL,
			nats.RootCAs(fleetCA.certPath),
			nats.ClientCert(rogueCert, rogueKey),
			nats.Timeout(1*time.Second),
			nats.NoReconnect(),
		); err == nil {
			nc.Close()
			t.Fatal("expected rogue CA NATS client certificate to be rejected")
		}

		// 2c. Authorized mTLS connections for watchdog-agent, web-interface, squad-agent, rag-engine
		var ragPermErrs, saPermErrs atomic.Int32
		wdNC, err := nats.Connect(tlsURL, nats.RootCAs(fleetCA.certPath), nats.ClientCert(wdCert, wdKey), nats.Timeout(2*time.Second))
		if err != nil {
			t.Fatalf("watchdog-agent NATS mTLS connect failed: %v\n%s", err, serverLogs.String())
		}
		defer wdNC.Close()

		wbNC, err := nats.Connect(tlsURL, nats.RootCAs(fleetCA.certPath), nats.ClientCert(wbCert, wbKey), nats.Timeout(2*time.Second))
		if err != nil {
			t.Fatalf("web-interface NATS mTLS connect failed: %v", err)
		}
		defer wbNC.Close()

		saNC, err := nats.Connect(
			tlsURL,
			nats.RootCAs(fleetCA.certPath),
			nats.ClientCert(saCert, saKey),
			nats.Timeout(2*time.Second),
			nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
				if err != nil && strings.Contains(strings.ToLower(err.Error()), "permissions violation") {
					saPermErrs.Add(1)
				}
			}),
		)
		if err != nil {
			t.Fatalf("squad-agent NATS mTLS connect failed: %v", err)
		}
		defer saNC.Close()

		ragNC, err := nats.Connect(
			tlsURL,
			nats.RootCAs(fleetCA.certPath),
			nats.ClientCert(ragCert, ragKey),
			nats.Timeout(2*time.Second),
			nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
				if err != nil && strings.Contains(strings.ToLower(err.Error()), "permissions violation") {
					ragPermErrs.Add(1)
				}
			}),
		)
		if err != nil {
			t.Fatalf("rag-engine NATS mTLS connect failed: %v", err)
		}
		defer ragNC.Close()

		// 2d. Verify allowed flow: squad-agent -> bastien-antigravity.rag.delta -> rag-engine
		deltaCh := make(chan string, 1)
		if _, err := ragNC.Subscribe("bastien-antigravity.rag.delta", func(m *nats.Msg) {
			deltaCh <- string(m.Data)
		}); err != nil {
			t.Fatalf("rag-engine subscribe rag.delta failed: %v", err)
		}
		if err := ragNC.FlushTimeout(2 * time.Second); err != nil {
			t.Fatalf("rag-engine flush failed: %v", err)
		}
		if err := saNC.Publish("bastien-antigravity.rag.delta", []byte(`{"action":"upsert","path":"README.md"}`)); err != nil {
			t.Fatalf("squad-agent publish rag.delta failed: %v", err)
		}
		_ = saNC.FlushTimeout(2 * time.Second)
		select {
		case got := <-deltaCh:
			if !strings.Contains(got, "README.md") {
				t.Fatalf("unexpected rag.delta payload: %q", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for squad-agent -> rag-engine delta event")
		}

		// 2e. Verify ACL DENY: rag-engine and squad-agent CANNOT publish to watchdog.node.>
		wdCmdCh := make(chan string, 4)
		if _, err := wdNC.Subscribe("bastien-antigravity.watchdog.node.>", func(m *nats.Msg) {
			wdCmdCh <- string(m.Data)
		}); err != nil {
			t.Fatalf("watchdog-agent subscribe watchdog.node.> failed: %v", err)
		}
		_ = wdNC.FlushTimeout(2 * time.Second)

		_ = ragNC.Publish("bastien-antigravity.watchdog.node.node-a.restart", []byte("ROGUE_FROM_RAG"))
		_ = ragNC.FlushTimeout(2 * time.Second)
		_ = saNC.Publish("bastien-antigravity.watchdog.node.node-a.restart", []byte("ROGUE_FROM_SQUAD"))
		_ = saNC.FlushTimeout(2 * time.Second)

		select {
		case leaked := <-wdCmdCh:
			t.Fatalf("ACL BREACH: unauthorized client delivered message to watchdog.node: %q", leaked)
		case <-time.After(300 * time.Millisecond):
		}
		if ragPermErrs.Load() == 0 || saPermErrs.Load() == 0 {
			t.Fatalf("expected NATS Permissions Violation callbacks for rag-engine (%d) and squad-agent (%d)", ragPermErrs.Load(), saPermErrs.Load())
		}

		// 2f. Verify ACL ALLOW: web-interface CAN publish supervision command to watchdog.node.>
		if err := wbNC.Publish("bastien-antigravity.watchdog.node.node-a.restart", []byte("AUTHORIZED_OPERATOR_RESTART")); err != nil {
			t.Fatalf("web-interface publish watchdog.node failed: %v", err)
		}
		_ = wbNC.FlushTimeout(2 * time.Second)
		select {
		case got := <-wdCmdCh:
			if got != "AUTHORIZED_OPERATOR_RESTART" {
				t.Fatalf("unexpected watchdog command payload: %q", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for authorized web-interface -> watchdog-agent command")
		}
	})

	// 3. Scoped per-service RSA keys & Machine B node-bundle zero-secret leakage
	t.Run("ScopedPerServiceRSAKeys_And_NodeBundle_ZeroSecretLeakage", func(t *testing.T) {
		tmpRoot := t.TempDir()
		caDir := filepath.Join(tmpRoot, "ca")
		keysDir := filepath.Join(tmpRoot, "keys")
		pubDir := filepath.Join(tmpRoot, "pubkeys")
		bundleDir := filepath.Join(tmpRoot, "bundle-rag-engine")

		configTool := filepath.Join(wsRoot, "distributed-config", "bin", "config-tool")
		if _, err := os.Stat(configTool); err != nil {
			t.Skipf("config-tool binary missing at %s; skipping node-bundle test", configTool)
		}

		// Pre-seed tele-remote scoped RSA keypair alongside master key in keysDir
		if out, err := exec.Command(configTool, "keygen", "--dir", keysDir, "--pub-dir", pubDir, "--service", "tele-remote").CombinedOutput(); err != nil {
			t.Fatalf("config-tool keygen tele-remote failed: %v\n%s", err, string(out))
		}

		pyExec := filepath.Join(wsRoot, "obsidian-brain", "08-Squad-Agent", ".venv", "bin", "python3")
		if _, err := os.Stat(pyExec); err != nil {
			pyExec = "python3"
		}
		script := fmt.Sprintf(`
import sys
from pathlib import Path
sys.path.insert(0, %q)
from node_bundle import NodeBundleBuilder
NodeBundleBuilder().build_bundle(
    node_host="100.64.0.25",
    service_name="rag-engine",
    core_host="100.64.0.10",
    out_dir=Path(%q),
    ca_dir=Path(%q),
    keys_dir=Path(%q),
    pubkeys_dir=Path(%q),
    archive=False,
)
`, filepath.Join(wsRoot, "docker-deployment", "scripts"), bundleDir, caDir, keysDir, pubDir)

		if out, err := exec.Command(pyExec, "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("node_bundle build failed: %v\n%s", err, string(out))
		}

		// Verify zero ca.key / tele-remote.pem / private.pem leakage
		for _, forbidden := range []string{
			filepath.Join(bundleDir, "tls", "ca.key"),
			filepath.Join(bundleDir, "keys", "tele-remote.pem"),
			filepath.Join(bundleDir, "keys", "private.pem"),
		} {
			if _, err := os.Stat(forbidden); err == nil {
				t.Fatalf("SECURITY VIOLATION: forbidden secret file leaked into Machine B bundle: %s", forbidden)
			}
		}

		// Encrypt one secret for rag-engine and one for tele-remote, verify Machine B keys only decrypt rag-engine
		ragPub, err := os.ReadFile(filepath.Join(bundleDir, "keys", "rag-engine.pub"))
		if err != nil {
			t.Fatalf("read rag-engine.pub: %v", err)
		}
		telePub, err := os.ReadFile(filepath.Join(pubDir, "tele-remote.pub"))
		if err != nil {
			t.Fatalf("read tele-remote.pub: %v", err)
		}
		ragEnc, err := dsecret.Encrypt("rag-scoped-secret", string(ragPub))
		if err != nil {
			t.Fatalf("encrypt rag secret: %v", err)
		}
		teleEnc, err := dsecret.Encrypt("tele-top-secret", string(telePub))
		if err != nil {
			t.Fatalf("encrypt tele secret: %v", err)
		}

		t.Setenv("BASTIEN_PRIVATE_KEY", "")
		t.Setenv("BASTIEN_PRIVATE_KEY_PATH", filepath.Join(bundleDir, "keys", "rag-engine.pem"))
		t.Setenv("BASTIEN_KEYS_DIR", filepath.Join(bundleDir, "keys"))
		dsecret.ResetKeyCache()
		defer dsecret.ResetKeyCache()

		gotRag, err := dsecret.DecryptForService(ragEnc, "rag-engine")
		if err != nil || gotRag != "rag-scoped-secret" {
			t.Fatalf("expected Machine B rag-engine.pem to decrypt rag secret, got %q (err=%v)", gotRag, err)
		}
		if _, err := dsecret.DecryptForService(teleEnc, "rag-engine"); err == nil {
			t.Fatal("SECURITY VIOLATION: Machine B rag-engine.pem decrypted tele-remote secret")
		}

		// Verify bundle production.yaml enforces tls:// NATS + verify-full TimescaleDB + rag_writer role
		prodBytes, err := os.ReadFile(filepath.Join(bundleDir, "config", "production.yaml"))
		if err != nil {
			t.Fatalf("read bundle production.yaml: %v", err)
		}
		var doc map[string]interface{}
		if err := yaml.Unmarshal(prodBytes, &doc); err != nil {
			t.Fatalf("parse bundle production.yaml: %v", err)
		}
		caps := doc["capabilities"].(map[string]interface{})
		tsCap := caps["timescale_db"].(map[string]interface{})
		if tsCap["sslmode"] != "verify-full" || tsCap["user"] != "rag_writer" {
			t.Fatalf("expected bundle timescale_db sslmode=verify-full user=rag_writer, got %+v", tsCap)
		}
		natsCap := caps["nats"].(map[string]interface{})
		servers := natsCap["servers"].([]interface{})
		if len(servers) == 0 || servers[0] != "tls://100.64.0.10:4222" {
			t.Fatalf("expected bundle nats server tls://100.64.0.10:4222, got %+v", servers)
		}
	})

	// 4. TimescaleDB sslmode=verify-full client DSNs & least-privilege SQL roles contract
	// (web-interface M2M/OIDC/RBAC & db_browser_reader scenarios reside in 02-Scenarios/private-go)
	t.Run("TimescaleDB_VerifyFullDSN_And_LeastPrivilegeSQLRolesContract", func(t *testing.T) {
		wdCfg := &toolbox_config.AppConfig{
			Config: &distributed_config.Config{
				Config: &dcore.Config{
					Capabilities: map[string]interface{}{
						"timescale_db": map[string]interface{}{
							"ip":       "timescale-db",
							"port":     "5432",
							"user":     "dbuser",
							"password": "fallback_password",
							"db_name":  "obsidiandb",
							"sslmode":  "verify-full",
						},
						"watchdog_agent": map[string]interface{}{
							"db_name": "obsidiandb",
						},
					},
				},
			},
			Local: map[string]interface{}{
				"watchdog_agent": map[string]interface{}{
					"db_user":     "watchdog_shipper",
					"db_password": "shipper_password",
				},
				"tls": map[string]interface{}{
					"ca_file":   "/etc/bastien/tls/ca.crt",
					"cert_file": "/etc/bastien/tls/watchdog-agent.crt",
					"key_file":  "/etc/bastien/tls/watchdog-agent.key",
				},
			},
		}
		dbCfg, err := shipper.ResolveDBConfigWithAppConfig(wdCfg)
		if err != nil {
			t.Fatalf("ResolveDBConfigWithAppConfig failed: %v", err)
		}
		if dbCfg.User != "watchdog_shipper" || dbCfg.SSLMode != "verify-full" {
			t.Fatalf("expected watchdog_shipper + verify-full, got %+v", dbCfg)
		}
		if dsn := dbCfg.DSN(); !strings.Contains(dsn, "sslmode=verify-full") || !strings.Contains(dsn, "sslrootcert=") {
			t.Fatalf("expected verify-full mTLS DSN, got %s", dsn)
		}

		initDir := filepath.Join(wsRoot, "docker-deployment", "modes", "docker", "init-db")
		rolesBytes, err := os.ReadFile(filepath.Join(initDir, "03-least-privilege-roles.sql"))
		if err != nil {
			if os.IsNotExist(err) {
				t.Skip("docker-deployment sibling repository not present in standalone public checkout; skipping SQL init-db file checks")
			}
			t.Fatalf("read 03-least-privilege-roles.sql: %v", err)
		}
		rolesSQL := string(rolesBytes)
		for _, tok := range []string{
			"watchdog_shipper",
			"rag_writer",
			"squad_incident_manager",
			"db_browser_reader",
			"REVOKE UPDATE, DELETE, TRUNCATE ON watchdog_agent.fleet_error_logs FROM watchdog_shipper",
			"REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON ALL TABLES IN SCHEMA watchdog_agent FROM rag_writer",
			"REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON watchdog_agent.fleet_error_logs FROM squad_incident_manager",
		} {
			if !strings.Contains(rolesSQL, tok) {
				t.Fatalf("03-least-privilege-roles.sql missing required isolation statement %q", tok)
			}
		}

		hbaBytes, err := os.ReadFile(filepath.Join(initDir, "04-pg-hba-tls.sh"))
		if err != nil {
			t.Fatalf("read 04-pg-hba-tls.sh: %v", err)
		}
		if !strings.Contains(string(hbaBytes), "clientcert=verify-ca") || !strings.Contains(string(hbaBytes), "hostnossl") {
			t.Fatal("04-pg-hba-tls.sh must enforce hostssl clientcert=verify-ca and reject hostnossl")
		}

		epBytes, err := os.ReadFile(filepath.Join(initDir, "postgres-tls-entrypoint.sh"))
		if err != nil {
			t.Fatalf("read postgres-tls-entrypoint.sh: %v", err)
		}
		if !strings.Contains(string(epBytes), "-c ssl=on") {
			t.Fatal("postgres-tls-entrypoint.sh must start PostgreSQL with -c ssl=on")
		}
	})
}

// -----------------------------------------------------------------------------

func TestPhase5HybridSecurity_ExpiredAndNotYetValidCertificates(t *testing.T) {
	dir := t.TempDir()
	fleetCA := generatePhase5CA(t, dir, "Bastien-Antigravity Fleet Root CA")
	srvCert, srvKey := fleetCA.issueLeaf(t, dir, "config-server", 101)
	expCert, expKey := fleetCA.issueLeafWithWindow(
		t, dir, "rag-engine", 102,
		time.Now().Add(-48*time.Hour),
		time.Now().Add(-1*time.Hour),
	)
	futureCert, futureKey := fleetCA.issueLeafWithWindow(
		t, dir, "rag-engine", 103,
		time.Now().Add(2*time.Hour),
		time.Now().Add(48*time.Hour),
	)

	srv, err := safesocket.CreateServerWithConfig("auto-hello:config-server", "127.0.0.1:0", safesocket.SocketConfig{
		CAFile:   fleetCA.certPath,
		CertFile: srvCert,
		KeyFile:  srvKey,
		TLSMode:  "strict",
	}, true)
	if err != nil {
		t.Fatalf("start strict auto-hello server: %v", err)
	}
	defer srv.Close()

	addr, err := srv.GetAddr()
	if err != nil {
		t.Fatalf("get server addr: %v", err)
	}

	cases := []struct {
		name string
		cert string
		key  string
	}{
		{"ExpiredLeafCertRejected", expCert, expKey},
		{"NotYetValidLeafCertRejected", futureCert, futureKey},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acceptRes := make(chan error, 1)
			go func() {
				conn, aErr := srv.Accept()
				if conn != nil {
					_ = conn.Close()
				}
				acceptRes <- aErr
			}()

			cli, dialErr := safesocket.CreateClientWithConfig("tls-hello:rag-engine", addr, safesocket.SocketConfig{
				CAFile:     fleetCA.certPath,
				CertFile:   tc.cert,
				KeyFile:    tc.key,
				ServerName: "127.0.0.1",
			}, true)
			if cli != nil {
				_ = cli.Close()
			}
			if dialErr == nil {
				select {
				case srvErr := <-acceptRes:
					if srvErr == nil {
						t.Fatalf("expected server to reject %s", tc.name)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("timeout waiting for rejection of %s", tc.name)
				}
			}
		})
	}
}

// -----------------------------------------------------------------------------

func TestPhase5HybridSecurity_PartialCorruptProvisioningAndRollingPolicy(t *testing.T) {
	dir := t.TempDir()
	fleetCA := generatePhase5CA(t, dir, "Bastien-Antigravity Fleet Root CA")
	srvCert, srvKey := fleetCA.issueLeaf(t, dir, "config-server", 201)
	cliCert, cliKey := fleetCA.issueLeaf(t, dir, "notif-server", 202)

	// 1. Partial TLS provisioning (cert without key) MUST fail fast even in auto mode
	partialCert := filepath.Join(dir, "partial.crt")
	if err := os.WriteFile(partialCert, []byte("-----BEGIN CERTIFICATE-----\nCORRUPT\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatalf("write partial cert: %v", err)
	}
	if srv, err := safesocket.CreateServerWithConfig("auto-hello:config-server", "127.0.0.1:0", safesocket.SocketConfig{
		CAFile:   fleetCA.certPath,
		CertFile: partialCert,
		KeyFile:  filepath.Join(dir, "missing.key"),
		TLSMode:  "auto",
	}, true); err == nil {
		_ = srv.Close()
		t.Fatal("expected partial/corrupt TLS provisioning to fail fast even in auto mode")
	}

	// 2. Rolling compatibility: auto mode accepts legacy loopback tcp-hello alongside mTLS tls-hello
	autoSrv, err := safesocket.CreateServerWithConfig("auto-hello:config-server", "127.0.0.1:0", safesocket.SocketConfig{
		CAFile:   fleetCA.certPath,
		CertFile: srvCert,
		KeyFile:  srvKey,
		TLSMode:  "auto",
	}, true)
	if err != nil {
		t.Fatalf("start auto server: %v", err)
	}
	defer autoSrv.Close()
	autoAddr, _ := autoSrv.GetAddr()

	acceptDone := make(chan error, 1)
	go func() {
		conn, aErr := autoSrv.Accept()
		if aErr != nil {
			acceptDone <- aErr
			return
		}
		defer conn.Close()
		_, rErr := conn.ReadMessage()
		acceptDone <- rErr
	}()
	legacyCli, err := safesocket.CreateClient("tcp-hello:notif-server", autoAddr, "", true)
	if err != nil {
		t.Fatalf("expected legacy loopback tcp-hello client to connect in auto mode: %v", err)
	}
	if err := legacyCli.Send([]byte("legacy-ping")); err != nil {
		t.Fatalf("legacy client send failed: %v", err)
	}
	_ = legacyCli.Close()
	if err := <-acceptDone; err != nil {
		t.Fatalf("auto server failed on legacy loopback tcp-hello: %v", err)
	}

	// 3. Rolling to strict mode immediately rejects legacy plaintext while accepting mTLS
	strictSrv, err := safesocket.CreateServerWithConfig("auto-hello:config-server", "127.0.0.1:0", safesocket.SocketConfig{
		CAFile:   fleetCA.certPath,
		CertFile: srvCert,
		KeyFile:  srvKey,
		TLSMode:  "strict",
	}, true)
	if err != nil {
		t.Fatalf("start strict server: %v", err)
	}
	defer strictSrv.Close()
	strictAddr, _ := strictSrv.GetAddr()

	go func() {
		conn, aErr := strictSrv.Accept()
		if conn != nil {
			_ = conn.Close()
		}
		acceptDone <- aErr
	}()
	plainCli, _ := safesocket.CreateClient("tcp-hello:notif-server", strictAddr, "", true)
	if plainCli != nil {
		_ = plainCli.Close()
	}
	if srvErr := <-acceptDone; srvErr == nil {
		t.Fatal("expected strict server to reject legacy plaintext tcp-hello")
	}

	go func() {
		conn, aErr := strictSrv.Accept()
		if aErr != nil {
			acceptDone <- aErr
			return
		}
		defer conn.Close()
		_, rErr := conn.ReadMessage()
		acceptDone <- rErr
	}()
	mtlsCli, err := safesocket.CreateClientWithConfig("tls-hello:notif-server", strictAddr, safesocket.SocketConfig{
		CAFile:     fleetCA.certPath,
		CertFile:   cliCert,
		KeyFile:    cliKey,
		ServerName: "127.0.0.1",
	}, true)
	if err != nil {
		t.Fatalf("expected mTLS client to succeed against strict server: %v", err)
	}
	if err := mtlsCli.Send([]byte("strict-mtls-ping")); err != nil {
		t.Fatalf("mTLS send failed: %v", err)
	}
	_ = mtlsCli.Close()
	if err := <-acceptDone; err != nil {
		t.Fatalf("strict server failed on valid mTLS client: %v", err)
	}
}
