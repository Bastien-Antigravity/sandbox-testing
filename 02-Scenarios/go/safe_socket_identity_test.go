package scenarios

// =============================================================================
// ESSENTIAL PROCESS:
// Verifies live Docker sandbox-log-server handshake identity recording when the
// containerized sandbox stack is running, skipping cleanly on native-only runs.
//
// DATA FLOW:
// 1. Input: Docker CLI inspection of the sandbox-log-server container.
// 2. Logic: Skips immediately if Docker or sandbox-log-server is inactive; otherwise
//    checks container logs for verified HelloMsg handshake identification.
// 3. Output: Pass/skip/fail scenario assertions.
//
// KEY PARAMETERS:
// - sandbox-log-server: Running Docker log-server container name.
// =============================================================================

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// -----------------------------------------------------------------------------

func TestSafeSocketIdentityHandshake(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("Docker CLI not found, skipping live container handshake test")
	}

	inspectCmd := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", "sandbox-log-server")
	inspectOut, err := inspectCmd.Output()
	if err != nil || strings.TrimSpace(string(inspectOut)) != "true" {
		t.Skip("sandbox-log-server container is not running, skipping live Docker handshake test")
	}

	t.Log("Waiting for notif-server to identify itself to sandbox-log-server...")
	time.Sleep(10 * time.Second)

	logCmd := exec.Command("docker", "logs", "sandbox-log-server")
	var out bytes.Buffer
	logCmd.Stdout = &out
	if err := logCmd.Run(); err != nil {
		t.Fatalf("failed to read sandbox-log-server logs: %v", err)
	}

	srvLogs := out.String()
	t.Logf("sandbox-log-server logs:\n%s", srvLogs)

	assert.Contains(t, srvLogs, "client identified via handshake as", "Log server should have identified a client via handshake")
	assert.Contains(t, srvLogs, "notif-server@", "Log server should have identified notif-server")
}
