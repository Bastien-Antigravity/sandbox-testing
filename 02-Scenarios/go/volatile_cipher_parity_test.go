package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository cryptographic wire-parity scenario proving that the stateless
// volatile secret encryption page & API in web-interface produces ENC(<base64>)
// tokens 100% bidirectionally compatible with distributed-config/src/secret.
//
// DATA FLOW:
// 1. Generate ephemeral RSA keypairs from both web-interface and distributed-config.
// 2. Encrypt via web-interface/src/crypto -> Decrypt via distributed-config/src/secret.
// 3. Encrypt via distributed-config/src/secret -> Decrypt via web-interface/src/crypto.
// 4. POST /api/v1/security/crypto via web-interface/src/router -> Decrypt via distributed-config.
//
// KEY PARAMETERS:
// - Runs 100% in-memory with zero disk keys or persistent state.
// =============================================================================

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	dc_secret "github.com/Bastien-Antigravity/distributed-config/src/secret"
	web_crypto "github.com/Bastien-Antigravity/web-interface/src/crypto"
	web_router "github.com/Bastien-Antigravity/web-interface/src/router"
)

// -----------------------------------------------------------------------------

func TestVolatileSecretCipherParity(t *testing.T) {
	// Direction 1: web-interface volatile encrypt -> distributed-config decrypt
	webPub, webPriv, err := web_crypto.GenerateVolatileKeyPair(2048)
	if err != nil {
		t.Fatalf("web_crypto.GenerateVolatileKeyPair failed: %v", err)
	}

	secretA := "timescale-reader-volatile-2026!#$"
	webEnc, err := web_crypto.EncryptVolatile(webPub, secretA)
	if err != nil {
		t.Fatalf("web_crypto.EncryptVolatile failed: %v", err)
	}

	dcDec, err := dc_secret.DecryptWithPrivateKeyPEM(webEnc, webPriv)
	if err != nil {
		t.Fatalf("dc_secret.DecryptWithPrivateKeyPEM failed on web-interface ciphertext: %v", err)
	}
	if dcDec != secretA {
		t.Fatalf("Direction 1 mismatch: got %q, want %q", dcDec, secretA)
	}

	// Direction 2: distributed-config volatile encrypt -> web-interface decrypt
	dcPub, dcPriv, err := dc_secret.GenerateEphemeralKeyPairPEM(2048)
	if err != nil {
		t.Fatalf("dc_secret.GenerateEphemeralKeyPairPEM failed: %v", err)
	}

	secretB := "nats-auth-token-cross-repo-parity"
	dcEnc, err := dc_secret.EncryptVolatile(secretB, dcPub)
	if err != nil {
		t.Fatalf("dc_secret.EncryptVolatile failed: %v", err)
	}

	webDec, err := web_crypto.DecryptVolatile(dcPriv, dcEnc)
	if err != nil {
		t.Fatalf("web_crypto.DecryptVolatile failed on distributed-config ciphertext: %v", err)
	}
	if webDec != secretB {
		t.Fatalf("Direction 2 mismatch: got %q, want %q", webDec, secretB)
	}

	// Direction 3: Full HTTP POST /api/v1/security/crypto -> distributed-config decrypt
	mux := http.NewServeMux()
	web_router.RegisterDynamicRoutes(mux, nil, nil, nil)

	reqBody, err := json.Marshal(map[string]string{
		"action":     "encrypt",
		"publicKey":  dcPub,
		"privateKey": dcPriv,
		"plaintext":  "end-to-end-volatile-web-secret",
	})
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/security/crypto", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/security/crypto returned %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected no-store Cache-Control header, got %q", cc)
	}

	var resp struct {
		Ciphertext   string `json:"ciphertext"`
		Verified     bool   `json:"verified"`
		VerifyStatus string `json:"verifyStatus"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode HTTP response: %v", err)
	}
	if !resp.Verified || resp.VerifyStatus != "verified" {
		t.Fatalf("expected verified encrypt response, got %+v", resp)
	}

	recovered, err := dc_secret.DecryptWithPrivateKeyPEM(resp.Ciphertext, dcPriv)
	if err != nil {
		t.Fatalf("distributed-config failed to decrypt web API ciphertext: %v", err)
	}
	if recovered != "end-to-end-volatile-web-secret" {
		t.Fatalf("HTTP->distributed-config parity mismatch: got %q", recovered)
	}
}

// -----------------------------------------------------------------------------

// TestWebCryptoClientCipherGoParity proves 100% bidirectional RSA-OAEP SHA-256
// ENC(...) wire parity between browser WebCrypto (secret-encryption.js) and
// Go distributed-config/src/secret across both PKIX/SPKI and PKCS#1 PEM formats.
func TestWebCryptoClientCipherGoParity(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node binary not available for WebCrypto cross-language parity check")
	}

	jsModulePath, err := filepath.Abs("../../../web-interface/web/static/js/secret-encryption.js")
	if err != nil {
		t.Fatalf("resolve secret-encryption.js path failed: %v", err)
	}

	dcPubPKIX, dcPrivPKCS1, err := dc_secret.GenerateEphemeralKeyPairPEM(2048)
	if err != nil {
		t.Fatalf("GenerateEphemeralKeyPairPEM failed: %v", err)
	}

	// Derive PKCS#1 public key PEM from the same RSA keypair to verify ASN.1 wrapping too.
	privKey, err := web_crypto.ParsePrivateKeyPEM(dcPrivPKCS1)
	if err != nil {
		t.Fatalf("ParsePrivateKeyPEM failed: %v", err)
	}
	dcPubPKCS1 := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PUBLIC KEY",
		Bytes: x509.MarshalPKCS1PublicKey(&privKey.PublicKey),
	}))

	goEncrypted, err := dc_secret.EncryptVolatile("go-to-browser-webcrypto-2026!", dcPubPKIX)
	if err != nil {
		t.Fatalf("dc_secret.EncryptVolatile failed: %v", err)
	}

	inputJSON, err := json.Marshal(map[string]string{
		"modulePath":  jsModulePath,
		"pubPKIX":     dcPubPKIX,
		"pubPKCS1":    dcPubPKCS1,
		"privPKCS1":   dcPrivPKCS1,
		"goEncrypted": goEncrypted,
		"secretPKIX":  "browser-spki-to-go-secret-2026!",
		"secretPKCS1": "browser-pkcs1-to-go-secret-2026!",
	})
	if err != nil {
		t.Fatalf("json.Marshal input failed: %v", err)
	}

	script := `
import { webcrypto } from 'node:crypto';
import { pathToFileURL } from 'node:url';
const chunks = [];
for await (const chunk of process.stdin) chunks.push(chunk);
const input = JSON.parse(Buffer.concat(chunks).toString('utf8'));
const mod = await import(pathToFileURL(input.modulePath).href);
const encPKIX = await mod.encryptVolatileWebCrypto(webcrypto.subtle, input.pubPKIX, input.secretPKIX);
const encPKCS1 = await mod.encryptVolatileWebCrypto(webcrypto.subtle, input.pubPKCS1, input.secretPKCS1);
const decFromGo = await mod.decryptVolatileWebCrypto(webcrypto.subtle, input.privPKCS1, input.goEncrypted);
process.stdout.write(JSON.stringify({ encPKIX, encPKCS1, decFromGo }));
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	cmd.Stdin = bytes.NewReader(inputJSON)
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node WebCrypto parity script failed: %v\nOutput: %s", err, string(outBytes))
	}

	var result struct {
		EncPKIX   string `json:"encPKIX"`
		EncPKCS1  string `json:"encPKCS1"`
		DecFromGo string `json:"decFromGo"`
	}
	if err := json.Unmarshal(outBytes, &result); err != nil {
		t.Fatalf("decode node output failed: %v (raw: %s)", err, string(outBytes))
	}

	if result.DecFromGo != "go-to-browser-webcrypto-2026!" {
		t.Fatalf("Go->WebCrypto decrypt mismatch: got %q", result.DecFromGo)
	}

	gotPKIX, err := dc_secret.DecryptWithPrivateKeyPEM(result.EncPKIX, dcPrivPKCS1)
	if err != nil {
		t.Fatalf("Go failed to decrypt WebCrypto SPKI ciphertext: %v", err)
	}
	if gotPKIX != "browser-spki-to-go-secret-2026!" {
		t.Fatalf("WebCrypto SPKI->Go mismatch: got %q", gotPKIX)
	}

	gotPKCS1, err := dc_secret.DecryptWithPrivateKeyPEM(result.EncPKCS1, dcPrivPKCS1)
	if err != nil {
		t.Fatalf("Go failed to decrypt WebCrypto PKCS#1 ciphertext: %v", err)
	}
	if gotPKCS1 != "browser-pkcs1-to-go-secret-2026!" {
		t.Fatalf("WebCrypto PKCS#1->Go mismatch: got %q", gotPKCS1)
	}
}
