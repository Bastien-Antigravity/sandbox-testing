package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Cross-repository Phase 1 hardening integration scenario verifying:
// Universal Logger non-destructive Flush() draining Flexible Logger AsyncSink
// to RollingFileWriter while keeping the logger operational afterwards.
// (Web-interface reverse proxy hardening lives in 02-Scenarios/private-go.)
//
// DATA FLOW:
// 1. Wires RollingFileWriter -> WriterSink -> AsyncSink -> LogEngine -> UniLog,
//    emits burst records, calls Flush(), verifies file durability, and logs again.
//
// KEY PARAMETERS:
// - None (In-memory & temp-dir file durability scenario).
// =============================================================================

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	flex_engine "github.com/Bastien-Antigravity/flexible-logger/src/engine"
	flex_factory "github.com/Bastien-Antigravity/flexible-logger/src/factory"
	flex_models "github.com/Bastien-Antigravity/flexible-logger/src/models"
	flex_serializers "github.com/Bastien-Antigravity/flexible-logger/src/serializers"
	flex_sink "github.com/Bastien-Antigravity/flexible-logger/src/sink"
	unilog_logger "github.com/Bastien-Antigravity/universal-logger/src/logger"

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
}
