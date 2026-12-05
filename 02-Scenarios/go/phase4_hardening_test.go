package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository Phase 4 Ecosystem Hardening verification suite covering
// TimescaleDB statement_timeout/compression/mTLS & mid-batch DB partition
// recovery in watchdog-agent, RAG Engine canonical zoning & NATS push delta-sync,
// and strict Python/orchestration compliance gates.
// External boundary failure policy: Fail-Fast test assertions with bounded timeouts.
//
// DATA FLOW:
// 1. Verifies watchdog-agent DBConfig DSN (statement_timeout, mTLS), compression
//    & retention DDL, and mid-batch DB drop cursor-freeze-then-recover semantics.
// 2. Executes RAG Engine zoning, SQL brain-stats backfill, NATS delta-sync, and
//    alignment dead-link disk ground-truth scenario tests.
// 3. Audits refactored Python/orchestration targets under --strict-imports --strict-lean.
//
// KEY PARAMETERS:
// - TestPhase4Hardening: End-to-end Phase 4 verification entry point.
// =============================================================================

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	toolbox_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/logger"
	"github.com/Bastien-Antigravity/watchdog-agent/src/shipper"
)

// -----------------------------------------------------------------------------

type phase4ChaosDB struct {
	dropFirst bool
	inserted  []*shipper.ParsedErrorLog
}

func (p *phase4ChaosDB) InsertBatch(_ context.Context, entries []*shipper.ParsedErrorLog) error {
	if p.dropFirst {
		p.dropFirst = false
		return errors.New("simulated network partition mid-batch")
	}
	p.inserted = append(p.inserted, entries...)
	return nil
}

func (p *phase4ChaosDB) Close() error { return nil }

// -----------------------------------------------------------------------------

func TestPhase4Hardening(t *testing.T) {
	wsRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve workspace root: %v", err)
	}

	t.Run("WatchdogShipper_StatementTimeout_MTLS_Compression_And_ChaosRecovery", func(t *testing.T) {
		dbCfg := shipper.DBConfig{
			Host:               "10.20.0.10",
			Port:               5432,
			User:               "shipper_svc",
			Password:           "s3cr3t",
			DBName:             "obsidiandb",
			SSLMode:            "verify-full",
			SSLRootCert:        "/etc/bastien/tls/ca.crt",
			SSLCertFile:        "/etc/bastien/tls/shipper.crt",
			SSLKeyFile:         "/etc/bastien/tls/shipper.key",
			StatementTimeoutMs: 12000,
		}
		dsn := dbCfg.DSN()
		for _, tok := range []string{
			"sslmode=verify-full",
			"sslrootcert=%2Fetc%2Fbastien%2Ftls%2Fca.crt",
			"sslcert=%2Fetc%2Fbastien%2Ftls%2Fshipper.crt",
			"sslkey=%2Fetc%2Fbastien%2Ftls%2Fshipper.key",
			"statement_timeout%3D12000",
		} {
			if !strings.Contains(dsn, tok) {
				t.Fatalf("expected DSN to include %q, got %s", tok, dsn)
			}
		}

		if !strings.Contains(shipper.FleetErrorLogsSchemaSQL, "add_compression_policy") ||
			!strings.Contains(shipper.FleetErrorLogsSchemaSQL, "add_retention_policy") {
			t.Fatal("expected FleetErrorLogsSchemaSQL to include both compression and retention policies")
		}

		tmpDir := t.TempDir()
		logDir := filepath.Join(tmpDir, "notif-server", "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatalf("mkdir logDir: %v", err)
		}
		logPath := filepath.Join(logDir, "notif-server.log")
		payload := "2026-12-03T10:00:00Z node-1 notif_server ERROR server.go Handle 42 transient upstream failure\n"
		if err := os.WriteFile(logPath, []byte(payload), 0o644); err != nil {
			t.Fatalf("write logPath: %v", err)
		}

		chaosDB := &phase4ChaosDB{dropFirst: true}
		ls, err := shipper.NewLogShipper(shipper.Config{
			RootDir:        tmpDir,
			CheckpointPath: filepath.Join(tmpDir, ".shipper_offsets.json"),
			DBConfig:       dbCfg,
			DBDialer: func(_ shipper.DBConfig) (shipper.BatchInserter, error) {
				return chaosDB, nil
			},
			Logger: toolbox_logger.EnsureSafeLogger(nil),
		})
		if err != nil {
			t.Fatalf("NewLogShipper: %v", err)
		}

		if _, err := ls.ScanAndShip(t.Context()); err == nil {
			t.Fatal("expected first ScanAndShip to fail under simulated DB partition")
		}
		shipped, err := ls.ScanAndShip(t.Context())
		if err != nil {
			t.Fatalf("expected second ScanAndShip to self-heal and succeed: %v", err)
		}
		if shipped != 1 || len(chaosDB.inserted) != 1 {
			t.Fatalf("expected 1 entry recovered after partition, got shipped=%d len=%d", shipped, len(chaosDB.inserted))
		}
	})

	t.Run("RAGEngine_Zoning_SQLStats_NatsDeltaSync_And_LinkGroundTruth", func(t *testing.T) {
		ragPytest := filepath.Join(wsRoot, "obsidian-brain", "09-RAG-Engine", ".venv", "bin", "pytest")
		if _, err := os.Stat(ragPytest); err != nil {
			t.Skipf("RAG Engine virtualenv pytest not present: %v", err)
		}
		ragRoot := filepath.Join(wsRoot, "obsidian-brain", "09-RAG-Engine")
		testFile := filepath.Join(ragRoot, "tests", "test_zoning_and_delta_sync.py")
		cmd := exec.Command(ragPytest, "--rootdir="+ragRoot, testFile, "-q")
		cmd.Dir = wsRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("RAG Phase 4 pytest failed: %v\n%s", err, string(out))
		}
	})

	t.Run("StrictPythonAndOrchestrationComplianceGate", func(t *testing.T) {
		squadPy := filepath.Join(wsRoot, "obsidian-brain", "08-Squad-Agent", ".venv", "bin", "python3")
		if _, err := os.Stat(squadPy); err != nil {
			t.Skipf("Squad Agent virtualenv python3 not present: %v", err)
		}
		auditor := filepath.Join(wsRoot, "obsidian-brain", "08-Squad-Agent", "src", "auditing", "validate_compliance.py")
		targets := []string{
			filepath.Join(wsRoot, "obsidian-brain", "08-Squad-Agent", "src", "agents", "autorepair.py"),
			filepath.Join(wsRoot, "obsidian-brain", "09-RAG-Engine", "main.py"),
			filepath.Join(wsRoot, "obsidian-brain", "09-RAG-Engine", "src", "core", "zoning.py"),
			filepath.Join(wsRoot, "obsidian-brain", "09-RAG-Engine", "src", "services", "watcher", "nats_delta_subscriber.py"),
			filepath.Join(wsRoot, "docker-deployment", "scripts", "fleet_guard", "param_inspector.py"),
			filepath.Join(wsRoot, "watchdog-agent", "src", "shipper"),
		}
		for _, target := range targets {
			cmd := exec.Command(squadPy, auditor, "--strict-imports", "--strict-lean", target)
			cmd.Dir = wsRoot
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("strict compliance failed for %s: %v\n%s", target, err, string(out))
			}
		}
	})
}
