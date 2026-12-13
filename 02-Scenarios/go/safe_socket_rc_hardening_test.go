package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Zone-2 cross-repository RC hardening scenarios validating safe-socket integrated
// with microservice-toolbox/conn_manager and microservice-toolbox/wiretap across:
// 1. Dual-mode auto-hello local plaintext vs mTLS PeerVerification + remote fail-closed policy.
// 2. Deterministic FlushTelemetry barrier parity with toolbox WireTap event capture.
// 3. End-to-end RUDP ordered delivery & SHM 0600 exclusive client ownership + reconnect.
//
// DATA FLOW:
// 1. Input: Ephemeral TLS certs, loopback TCP/UDP ports, and temp SHM ring paths.
// 2. Logic: Exercises conn_manager.NetworkManager, wiretap, and safesocket facades.
// 3. Output: Zero-skip deterministic cross-repository assertions.
//
// KEY PARAMETERS:
// - t: Standard Go testing handle.
// =============================================================================

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/conn_manager"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/wiretap"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	"github.com/Bastien-Antigravity/safe-socket/src/interfaces"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------

func TestSafeSocketRCHardening(t *testing.T) {
	t.Run("ConnManager_AutoHello_PeerVerification_And_WireTapFlushBarrier", func(t *testing.T) {
		certDir := t.TempDir()
		fleetCA := generatePhase5CA(t, certDir, "Bastien RC Test CA")
		srvCert, srvKey := fleetCA.issueLeaf(t, certDir, "config-server", 101)
		cliCert, cliKey := fleetCA.issueLeaf(t, certDir, "notif-server", 102)

		// Enable WireTap + SafeSocket telemetry and restore cleanly on exit
		wiretap.Reset()
		wiretap.SetEnabled(true)
		defer func() {
			wiretap.SetEnabled(false)
			safesocket.SetTelemetryEnabled(false)
			safesocket.SetTelemetryHook(nil)
			wiretap.Reset()
		}()

		// Attach toolbox WireTap hook to safe-socket telemetry
		var hookMu sync.Mutex
		var observed []safesocket.TelemetryEvent
		safesocket.SetTelemetryHook(func(ev safesocket.TelemetryEvent) {
			hookMu.Lock()
			observed = append(observed, ev)
			hookMu.Unlock()
		})
		safesocket.SetTelemetryEnabled(true)

		srv, err := safesocket.CreateServerWithConfig("auto-hello:config-server", "127.0.0.1:0", safesocket.SocketConfig{
			CAFile:          fleetCA.certPath,
			CertFile:        srvCert,
			KeyFile:         srvKey,
			TLSMode:         "auto",
			ShutdownTimeout: 1 * time.Second,
		}, true)
		require.NoError(t, err)
		defer func() { _ = srv.Close() }()

		addr, err := srv.GetAddr()
		require.NoError(t, err)
		host, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)

		// 1. Accept local plaintext peer via conn_manager.NetworkManager (auto-hello local)
		localVerifCh := make(chan safesocket.PeerVerification, 1)
		go func() {
			conn, aErr := srv.Accept()
			if aErr != nil {
				localVerifCh <- safesocket.PeerVerification{}
				return
			}
			defer func() { _ = conn.Close() }()
			v, _ := safesocket.GetPeerVerification(conn)
			_, _ = conn.ReadMessage()
			localVerifCh <- v
		}()

		nm := conn_manager.NewNetworkManager(nil, nil)
		localEP := conn_manager.NewEndpoint(host, port, "", "auto-hello:notif-server")
		managedConn, err := nm.EstablishConnection(localEP)
		require.NoError(t, err)
		_, err = managedConn.Write([]byte("rc-local-ping"))
		require.NoError(t, err)
		require.NoError(t, managedConn.Close())

		localVerif := <-localVerifCh
		require.Equal(t, safesocket.PeerAuthClaimed, localVerif.Level)
		require.False(t, localVerif.IsAuthenticated())
		require.True(t, localVerif.IsLocal)
		require.Equal(t, "notif-server", localVerif.ClaimedName)

		// 2. Accept mTLS peer on the SAME port -> PeerAuthServiceAuthenticated
		mtlsVerifCh := make(chan safesocket.PeerVerification, 1)
		go func() {
			conn, aErr := srv.Accept()
			if aErr != nil {
				mtlsVerifCh <- safesocket.PeerVerification{}
				return
			}
			defer func() { _ = conn.Close() }()
			v, _ := safesocket.GetPeerVerification(conn)
			_, _ = conn.ReadMessage()
			mtlsVerifCh <- v
		}()

		mtlsCli, err := safesocket.CreateClientWithConfig("tls-hello:notif-server", addr, safesocket.SocketConfig{
			CAFile:     fleetCA.certPath,
			CertFile:   cliCert,
			KeyFile:    cliKey,
			ServerName: "127.0.0.1",
		}, true)
		require.NoError(t, err)
		require.NoError(t, mtlsCli.Send([]byte("rc-mtls-ping")))
		require.NoError(t, mtlsCli.Close())

		mtlsVerif := <-mtlsVerifCh
		require.Equal(t, safesocket.PeerAuthServiceAuthenticated, mtlsVerif.Level)
		require.True(t, mtlsVerif.IsAuthenticated())
		require.True(t, mtlsVerif.IsTLS)

		// 3. Remote unprovisioned auto-hello client fails closed with ErrTLSCredentialsRequired
		missingDir := filepath.Join(t.TempDir(), "missing-tls")
		_, remoteErr := safesocket.CreateClientWithConfig("auto-hello:notif-server", "198.51.100.88:9020", safesocket.SocketConfig{
			CAFile:           filepath.Join(missingDir, "ca.crt"),
			CertFile:         filepath.Join(missingDir, "notif-server.crt"),
			KeyFile:          filepath.Join(missingDir, "notif-server.key"),
			TLSMode:          "auto",
			HandshakeTimeout: 200 * time.Millisecond,
		}, true)
		require.ErrorIs(t, remoteErr, safesocket.ErrTLSCredentialsRequired)

		// 4. Deterministic barrier FlushTelemetry guarantees all emitted events completed
		require.True(t, safesocket.FlushTelemetry(2*time.Second))
		hookMu.Lock()
		eventCount := len(observed)
		hookMu.Unlock()
		require.GreaterOrEqual(t, eventCount, 4)
		require.GreaterOrEqual(t, safesocket.ProcessedTelemetryEvents(), uint64(4))
	})

	t.Run("RUDP_OrderedDelivery_And_SHM_Exclusive0600Reconnect", func(t *testing.T) {
		// 1. Reliable UDP end-to-end ordered sequence
		udpCfg := safesocket.SocketConfig{Reliable: true, Deadline: 3 * time.Second}
		udpSrv, err := safesocket.CreateServerWithConfig("udp:rc-rudp-srv", "127.0.0.1:0", udpCfg, true)
		require.NoError(t, err)
		defer func() { _ = udpSrv.Close() }()
		udpAddr, err := udpSrv.GetAddr()
		require.NoError(t, err)

		const msgCount = 10
		udpServerErr := make(chan error, 1)
		go func() {
			conn, aErr := udpSrv.Accept()
			if aErr != nil {
				udpServerErr <- aErr
				return
			}
			defer func() { _ = conn.Close() }()
			for i := 0; i < msgCount; i++ {
				msg, rErr := conn.ReadMessage()
				if rErr != nil {
					udpServerErr <- rErr
					return
				}
				if _, wErr := conn.Write(msg); wErr != nil {
					udpServerErr <- wErr
					return
				}
			}
			udpServerErr <- nil
		}()

		udpCli, err := safesocket.CreateClientWithConfig("udp:rc-rudp-cli", udpAddr, udpCfg, true)
		require.NoError(t, err)
		defer func() { _ = udpCli.Close() }()

		for i := 0; i < msgCount; i++ {
			payload := []byte("rudp-seq-" + string(rune('0'+i)))
			require.NoError(t, udpCli.Send(payload))
			reply, rErr := udpCli.Receive()
			require.NoError(t, rErr)
			require.Equal(t, payload, reply)
		}
		require.NoError(t, <-udpServerErr)

		// 2. SHM 0600 default permissions + exclusive attach rejection + clean reconnect
		shmPath := filepath.Join(t.TempDir(), "rc_exclusive.shm")
		shmSrv, err := safesocket.CreateServer("shm-hello:rc-shm-srv", shmPath, "", true)
		require.NoError(t, err)
		defer func() { _ = shmSrv.Close() }()

		stat, err := os.Stat(shmPath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), stat.Mode().Perm())

		srvConnCh := make(chan interfaces.TransportConnection, 2)
		go func() {
			for i := 0; i < 2; i++ {
				c, aErr := shmSrv.Accept()
				if aErr != nil {
					return
				}
				srvConnCh <- c
			}
		}()

		cli1, err := safesocket.CreateClient("shm-hello:rc-shm-cli-1", shmPath, "", true)
		require.NoError(t, err)
		srvConn1 := <-srvConnCh

		// Concurrent second client MUST be rejected with ErrShmBusy
		_, busyErr := safesocket.CreateClient("shm-hello:rc-shm-cli-2", shmPath, "", true)
		require.True(t, errors.Is(busyErr, safesocket.ErrShmBusy), "expected ErrShmBusy, got %v", busyErr)

		// Active cli1 -> srvConn1 unaffected
		require.NoError(t, cli1.Send([]byte("shm-gen-1")))
		msg1, err := srvConn1.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "shm-gen-1", string(msg1))

		// Clean close releases slot for generation 2 reconnect
		require.NoError(t, cli1.Close())
		require.NoError(t, srvConn1.Close())

		cli2, err := safesocket.CreateClient("shm-hello:rc-shm-cli-2", shmPath, "", true)
		require.NoError(t, err)
		defer func() { _ = cli2.Close() }()
		srvConn2 := <-srvConnCh
		defer func() { _ = srvConn2.Close() }()

		require.NoError(t, cli2.Send([]byte("shm-gen-2")))
		msg2, err := srvConn2.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "shm-gen-2", string(msg2))
	})
}
