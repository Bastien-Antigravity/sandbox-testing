package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository Phase 3 hardening scenarios verifying:
// 1. End-to-end uint64 (> math.MaxInt32) ConfigMsg.Version wire compatibility
//    and OCC enforcement between distributed-config and config-server.
// 2. Backward-compatible dual timestamp (Unix int64 + RFC3339 timestamp_utc)
//    contract parity across config-server (/api/v1/status & /api/v1/config/status)
//    and watchdog-agent REST control planes.
// 3. SafeSocket shared-memory 128-byte cache-line isolation and forever-mode
//    dead-peer PID liveness exit (io.EOF without spin stalls).
//
// DATA FLOW:
// 1. Subtest 1 round-trips PUT_SYNC + ACK + BROADCAST_SYNC with version > 2^31-1.
// 2. Subtest 2 invokes REST handlers via httptest and validates both timestamp fields.
// 3. Subtest 3 opens an SHM ring buffer pair, exchanges frames, injects a dead PID,
//    and verifies immediate io.EOF release.
//
// KEY PARAMETERS:
// - secretless/sandbox-safe: Uses in-memory handlers and t.TempDir() SHM files.
// =============================================================================

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	config_core "github.com/Bastien-Antigravity/config-server/src/core"
	config_rest "github.com/Bastien-Antigravity/config-server/src/rest"
	config_store "github.com/Bastien-Antigravity/config-server/src/store"
	dist_core "github.com/Bastien-Antigravity/distributed-config/src/core"
	dist_network "github.com/Bastien-Antigravity/distributed-config/src/network"
	config_pb "github.com/Bastien-Antigravity/distributed-config/src/schemas"
	"github.com/Bastien-Antigravity/safe-socket/src/transports"
	watchdog_core "github.com/Bastien-Antigravity/watchdog-agent/src/core"
	watchdog_rest "github.com/Bastien-Antigravity/watchdog-agent/src/rest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// -----------------------------------------------------------------------------

type phase3ConfigCtrlStub struct {
	ver uint64
}

func (s *phase3ConfigCtrlStub) GetConfig(ctx context.Context, section, key string) (string, bool, error) {
	return "v", true, nil
}
func (s *phase3ConfigCtrlStub) SetConfig(ctx context.Context, section, key, value string) error {
	s.ver++
	return nil
}
func (s *phase3ConfigCtrlStub) SetConfigWithOCC(ctx context.Context, section, key, value string, expected uint64) error {
	s.ver++
	return nil
}
func (s *phase3ConfigCtrlStub) DeleteConfig(ctx context.Context, section, key string) error {
	s.ver++
	return nil
}
func (s *phase3ConfigCtrlStub) ListConfig(ctx context.Context) (config_store.ConfigMap, error) {
	return config_store.ConfigMap{"app": {"k": "v"}}, nil
}
func (s *phase3ConfigCtrlStub) ReloadConfig(ctx context.Context) error  { return nil }
func (s *phase3ConfigCtrlStub) PersistConfig(ctx context.Context) error { return nil }
func (s *phase3ConfigCtrlStub) GetStoreVersion(ctx context.Context) uint64 {
	return s.ver
}
func (s *phase3ConfigCtrlStub) GetStatus(ctx context.Context) (config_core.StatusInfo, error) {
	return config_core.StatusInfo{
		Healthy:      true,
		Status:       "Running",
		Version:      "1.0.0",
		StoreVersion: s.ver,
		Timestamp:    time.Now().Unix(),
	}, nil
}

type phase3WatchdogCtrlStub struct{}

func (w *phase3WatchdogCtrlStub) GetStatus(ctx context.Context) (watchdog_core.WatchdogStatusInfo, error) {
	return watchdog_core.WatchdogStatusInfo{Healthy: true, Status: "Running", Timestamp: time.Now().Unix()}, nil
}
func (w *phase3WatchdogCtrlStub) RestartService(ctx context.Context, name string) error { return nil }
func (w *phase3WatchdogCtrlStub) RestartAll(ctx context.Context) error                  { return nil }
func (w *phase3WatchdogCtrlStub) PauseService(ctx context.Context, name string) error   { return nil }
func (w *phase3WatchdogCtrlStub) ResumeService(ctx context.Context, name string) error  { return nil }

// -----------------------------------------------------------------------------

func TestPhase3Hardening(t *testing.T) {
	t.Run("Uint64ConfigVersionEndToEndOCCAndBroadcast", func(t *testing.T) {
		st := config_store.NewStore()
		baseVer := uint64(math.MaxInt32) + 42
		appliedVer := st.ReplaceWithVersion(config_store.ConfigMap{"cluster": {"epoch": "initial"}}, baseVer)
		require.Equal(t, baseVer, appliedVer)

		clientCfg := &dist_core.Config{}
		clientCfg.Set(map[string]map[string]string{})
		protoHandler := dist_network.NewConfigHandler("phase3-client", clientCfg)

		// 1. Valid OCC PUT_SYNC at uint64 > MaxInt32 succeeds and advances to baseVer + 1
		outWire, err := protoHandler.HandleOutgoingWithVersion(
			config_pb.ConfigMsg_PUT_SYNC,
			map[string]map[string]string{"cluster": {"epoch": "beyond-int32"}},
			baseVer,
		)
		require.NoError(t, err)

		ackMsg, err := config_core.ProcessRequest(outWire, st, nil, nil)
		require.NoError(t, err)
		require.Equal(t, config_pb.ConfigMsg_ACK, ackMsg.Command)
		require.Equal(t, baseVer+1, ackMsg.Version)

		ackBytes, err := proto.Marshal(ackMsg)
		require.NoError(t, err)
		require.NoError(t, protoHandler.HandleIncoming(ackBytes))
		require.Equal(t, baseVer+1, protoHandler.GetLastSeenVersion())

		// 2. Stale OCC PUT_SYNC with previous uint64 version is rejected
		staleWire, err := protoHandler.HandleOutgoingWithVersion(
			config_pb.ConfigMsg_PUT_SYNC,
			map[string]map[string]string{"cluster": {"epoch": "stale-overwrite"}},
			baseVer,
		)
		require.NoError(t, err)
		errMsg, err := config_core.ProcessRequest(staleWire, st, nil, nil)
		require.NoError(t, err)
		require.Equal(t, config_pb.ConfigMsg_ERROR, errMsg.Command)
		require.Contains(t, string(errMsg.Payload), "version mismatch")

		// 3. Server broadcast at baseVer + 2 updates client LiveConfig and monotonic version
		snapPayload, err := json.Marshal(map[string]map[string]string{"cluster": {"epoch": "broadcast-v2"}})
		require.NoError(t, err)
		bcastBytes, err := proto.Marshal(&config_pb.ConfigMsg{
			Command: config_pb.ConfigMsg_BROADCAST_SYNC,
			Payload: snapPayload,
			Version: baseVer + 2,
		})
		require.NoError(t, err)
		require.NoError(t, protoHandler.HandleIncoming(bcastBytes))
		require.Equal(t, baseVer+2, protoHandler.GetLastSeenVersion())
		require.Equal(t, "broadcast-v2", clientCfg.Get("cluster", "epoch"))
	})

	t.Run("RFC3339DualTimestampParityAcrossConfigAndWatchdogREST", func(t *testing.T) {
		cfgHandler := config_rest.NewRESTHandler(&phase3ConfigCtrlStub{ver: uint64(math.MaxInt32) + 10}, nil).Handler()

		for _, route := range []string{"/api/v1/status", "/api/v1/config/status"} {
			req := httptest.NewRequest(http.MethodGet, route, nil)
			rr := httptest.NewRecorder()
			cfgHandler.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code, "route %s must return 200 OK", route)

			var body map[string]interface{}
			require.NoError(t, json.NewDecoder(rr.Body).Decode(&body))
			require.NotZero(t, body["timestamp"])
			tsUTC, ok := body["timestamp_utc"].(string)
			require.True(t, ok && tsUTC != "", "expected non-empty timestamp_utc on %s", route)
			_, parseErr := time.Parse(time.RFC3339, tsUTC)
			require.NoError(t, parseErr)
		}

		setReq := httptest.NewRequest(http.MethodPost, "/api/v1/config/set", bytes.NewBufferString(`{"section":"app","key":"k","value":"v"}`))
		setRr := httptest.NewRecorder()
		cfgHandler.ServeHTTP(setRr, setReq)
		require.Equal(t, http.StatusOK, setRr.Code)
		var setBody map[string]interface{}
		require.NoError(t, json.NewDecoder(setRr.Body).Decode(&setBody))
		_, parseErr := time.Parse(time.RFC3339, setBody["timestamp_utc"].(string))
		require.NoError(t, parseErr)

		wdHandler := watchdog_rest.NewRESTHandler(&phase3WatchdogCtrlStub{}, nil).Handler()
		wdReq := httptest.NewRequest(http.MethodPost, "/api/v1/watchdog/pause", strings.NewReader(`{"name":"config-server"}`))
		wdRr := httptest.NewRecorder()
		wdHandler.ServeHTTP(wdRr, wdReq)
		require.Equal(t, http.StatusOK, wdRr.Code)
		var wdBody map[string]interface{}
		require.NoError(t, json.NewDecoder(wdRr.Body).Decode(&wdBody))
		require.NotZero(t, wdBody["timestamp"])
		_, wdParseErr := time.Parse(time.RFC3339, wdBody["timestamp_utc"].(string))
		require.NoError(t, wdParseErr)
	})

	t.Run("SafeSocketSHMCacheLineAlignmentAndDeadPeerExit", func(t *testing.T) {
		require.Equal(t, 0, transports.OffsetHeadA%128)
		require.Equal(t, 0, transports.OffsetTailA%128)
		require.Equal(t, 0, transports.OffsetHeadB%128)
		require.Equal(t, 0, transports.OffsetTailB%128)

		shmPath := filepath.Join(t.TempDir(), "phase3_scenario.shm")
		ln, err := transports.ListenShm(shmPath, 0)
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		srvCh := make(chan *transports.ShmTransport, 1)
		go func() {
			c, aErr := ln.Accept()
			if aErr == nil {
				srvCh <- c.(*transports.ShmTransport)
			}
		}()

		cliConn, err := transports.ConnectShm(shmPath, 0)
		require.NoError(t, err)
		defer func() { _ = cliConn.Close() }()

		srvSock := <-srvCh
		defer func() { _ = srvSock.Close() }()

		_, err = cliConn.Write([]byte("hello-shm"))
		require.NoError(t, err)
		frame, err := srvSock.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "hello-shm", string(frame))

		// Simulate abrupt peer death in forever mode (Deadline=0)
		atomic.StoreUint64(srvSock.PeerPID, 99999999)
		errCh := make(chan error, 1)
		go func() {
			_, rErr := srvSock.ReadMessage()
			errCh <- rErr
		}()

		select {
		case rErr := <-errCh:
			require.ErrorIs(t, rErr, io.EOF)
		case <-time.After(1 * time.Second):
			t.Fatal("SHM ReadMessage hung past 1s after remote peer PID became dead")
		}
	})
}
