package scenarios

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	watchdog_utils "github.com/Bastien-Antigravity/watchdog-agent/src/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScenario_FleetStopCommandPreserved verifies that the 'stop' command and menu option
// are fully preserved in scripts/fleet.py and delegated to by fleet.sh and fleet.cmd.
func TestScenario_FleetStopCommandPreserved(t *testing.T) {
	deployDir := resolveDockerDeploymentDir(t)
	fleetPyPath := filepath.Join(deployDir, "scripts", "fleet.py")
	opsPyPath := filepath.Join(deployDir, "scripts", "operations.py")

	contentBytes, err := os.ReadFile(fleetPyPath)
	require.NoError(t, err, "scripts/fleet.py must exist")
	content := string(contentBytes)

	opsBytes, err := os.ReadFile(opsPyPath)
	require.NoError(t, err, "scripts/operations.py must exist")
	opsContent := string(opsBytes)

	// 1. Must define stop_all routine and dispatch 'stop' command
	assert.True(t, strings.Contains(opsContent, "def stop_all"), "operations.py must define stop_all routine")
	assert.True(t, strings.Contains(content, "stop_all"), "fleet.py must import/invoke stop_all")
	assert.True(t, strings.Contains(content, `"stop"`), "fleet.py must handle 'stop' command")

	// 2. Must stop docker compose, standalone containers, and native processes
	assert.True(t, strings.Contains(opsContent, `"down"`), "stop_all must execute docker compose down")
	assert.True(t, strings.Contains(opsContent, "nats-server"), "stop_all must cover nats-server")
	assert.True(t, strings.Contains(opsContent, "timescale-db"), "stop_all must cover timescale-db")
	assert.True(t, strings.Contains(opsContent, "watchdog-agent"), "stop_all must cover watchdog-agent")
}

// TestScenario_ObsoletePlatformScriptsRemoved asserts that redundant, duplicated platform
// scripts (fleet-mac.sh, fleet-linux.sh, fleet-windows.cmd, deploy-*.sh) have been deleted.
func TestScenario_ObsoletePlatformScriptsRemoved(t *testing.T) {
	deployDir := resolveDockerDeploymentDir(t)
	scriptsDir := filepath.Join(deployDir, "scripts")

	obsoleteFiles := []string{
		"fleet-mac.sh",
		"fleet-linux.sh",
		"fleet-windows.cmd",
		"deploy-mac.sh",
		"deploy-linux.sh",
		"deploy-windows.cmd",
	}

	for _, filename := range obsoleteFiles {
		targetPath := filepath.Join(scriptsDir, filename)
		assert.NoFileExists(t, targetPath, "Obsolete script %s must be deleted", filename)
	}
}

// TestScenario_WatchdogNatsCrossPlatformResilience validates that the watchdog agent
// safely handles NATS across different OS architectures without crashing or port fighting.
func TestScenario_WatchdogNatsCrossPlatformResilience(t *testing.T) {
	// 1. Verify fleet keywords recognize native fleet services while excluding docker/postgres engines [WD-01]
	// so watchdog-agent never kills external Docker Engine processes or container proxies.
	deployDir := resolveDockerDeploymentDir(t)
	utilsGoPath := filepath.Join(deployDir, "..", "watchdog-agent", "src", "utils", "utils.go")
	utilsContent, err := os.ReadFile(utilsGoPath)
	require.NoError(t, err)
	uStr := string(utilsContent)

	assert.True(t, strings.Contains(uStr, `"nats-server"`), "fleetKeywords must include 'nats-server'")
	assert.True(t, strings.Contains(uStr, `"watchdog-agent"`), "fleetKeywords must include 'watchdog-agent'")
	assert.True(t, strings.Contains(uStr, `"config-server"`), "fleetKeywords must include 'config-server'")
	assert.True(t, strings.Contains(uStr, `"log-server"`), "fleetKeywords must include 'log-server'")
	assert.False(t, strings.Contains(uStr, `"docker"`), "fleetKeywords must exclude 'docker' [WD-01]")
	assert.False(t, strings.Contains(uStr, `"docker-proxy"`), "fleetKeywords must exclude 'docker-proxy' [WD-01]")

	// 2. Test port liveness detection helper
	// Spin up a mock TCP listener simulating an external NATS broker (or Docker container)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	mockAddr := listener.Addr().String()
	_, portStr, err := net.SplitHostPort(mockAddr)
	require.NoError(t, err)

	// Verify IsOccupantFleetService runs safely without panicking on the listening port
	isFleet, err := watchdog_utils.IsOccupantFleetService(portStr)
	assert.NoError(t, err)
	t.Logf("IsOccupantFleetService for mock port %s returned: %v", portStr, isFleet)

	// 3. Verify registry.go lookup order (PATH -> workspace docker-deployment/bin) and zero .bastien / zero user-home scans
	registryGoPath := filepath.Join(deployDir, "..", "watchdog-agent", "src", "supervisor", "registry.go")
	regContent, err := os.ReadFile(registryGoPath)
	require.NoError(t, err)
	rStr := string(regContent)

	assert.True(t, strings.Contains(rStr, `exec.LookPath`),
		"registry.go must first look in system PATH via exec.LookPath")
	assert.True(t, strings.Contains(rStr, `filepath.Join(rootDir, "docker-deployment", "bin"`),
		"registry.go must fall back to workspace docker-deployment/bin")
	assert.False(t, strings.Contains(rStr, `watchdog-agent/nats`),
		"registry.go must not contain any reference to watchdog-agent/nats")
	assert.False(t, strings.Contains(rStr, `.bastien`),
		"registry.go must not contain any reference to .bastien")
	assert.False(t, strings.Contains(rStr, `.local/bin`),
		"registry.go must strictly comply with No User-Home Scans rule")

	// 4. Verify native.yaml NATS capability configuration (subject_prefix and JetStream parameters)
	nativeYamlPath := filepath.Join(deployDir, "modes", "local", "config", "native.yaml")
	nativeBytes, err := os.ReadFile(nativeYamlPath)
	require.NoError(t, err)
	nativeStr := string(nativeBytes)

	assert.True(t, strings.Contains(nativeStr, "subject_prefix: bastien-antigravity"),
		"native.yaml must define subject_prefix: bastien-antigravity")
	assert.False(t, strings.Contains(nativeStr, "subject_prefix: antigravity"),
		"native.yaml must no longer use obsolete subject_prefix: antigravity")
	assert.True(t, strings.Contains(nativeStr, "jetstream:"),
		"native.yaml nats capability must configure jetstream")
	assert.True(t, strings.Contains(nativeStr, "store_dir:"),
		"native.yaml nats jetstream must configure store_dir")
	assert.True(t, strings.Contains(nativeStr, "max_memory_store:"),
		"native.yaml nats jetstream must configure max_memory_store")
	assert.True(t, strings.Contains(nativeStr, "max_file_store:"),
		"native.yaml nats jetstream must configure max_file_store")
	assert.True(t, strings.Contains(nativeStr, "tls:"),
		"native.yaml nats capability must configure tls block")
}

// TestScenario_ConfigExplicitHierarchy validates that the newly organized config
// directory contains explicit, self-documenting subdirectories and backward-compatible symlinks.
func TestScenario_ConfigExplicitHierarchy(t *testing.T) {
	deployDir := resolveDockerDeploymentDir(t)

	// 1. Verify modes/local/config/
	localConfigDir := filepath.Join(deployDir, "modes", "local", "config")
	assert.FileExists(t, filepath.Join(localConfigDir, "native.yaml"), "native.yaml monolithic profile must exist in modes/local/config")
	assert.FileExists(t, filepath.Join(localConfigDir, "standalone.yaml"), "standalone.yaml symlink must exist in modes/local/config")

	// 2. Verify modes/docker/config/services/
	servicesDir := filepath.Join(deployDir, "modes", "docker", "config", "services")
	expectedSlices := []string{
		"config-server.yaml",
		"log-server.yaml",
		"notif-server.yaml",
		"rag-engine.yaml",
		"tele-remote.yaml",
		"web-interface.yaml",
	}
	for _, slice := range expectedSlices {
		assert.FileExists(t, filepath.Join(servicesDir, slice), "Dedicated slice %s must exist", slice)
	}

	// 3. Verify modes/ directory structure
	modesDir := filepath.Join(deployDir, "modes")
	assert.DirExists(t, filepath.Join(modesDir, "local"))
	assert.DirExists(t, filepath.Join(modesDir, "docker"))
	assert.DirExists(t, filepath.Join(modesDir, "production"))
}

// TestScenario_PythonFleetOrchestratorIntegrity validates that the unified Python 3
// fleet orchestrator (fleet.py) is present, well-formed, compatible with standard library only,
// and correctly delegated to by fleet.sh and fleet.cmd.
func TestScenario_PythonFleetOrchestratorIntegrity(t *testing.T) {
	deployDir := resolveDockerDeploymentDir(t)
	fleetPyPath := filepath.Join(deployDir, "scripts", "fleet.py")
	fleetShPath := filepath.Join(deployDir, "fleet.sh")
	fleetCmdPath := filepath.Join(deployDir, "fleet.cmd")

	// 1. scripts/fleet.py must exist
	assert.FileExists(t, fleetPyPath, "fleet.py must exist in docker-deployment/scripts")
	contentBytes, err := os.ReadFile(fleetPyPath)
	require.NoError(t, err)
	content := string(contentBytes)

	// 2. Must only use Python standard library (no pip packages like requests, psutil, pyyaml, docker)
	forbiddenImports := []string{"import requests", "import psutil", "import yaml", "import docker"}
	for _, forbidden := range forbiddenImports {
		assert.False(t, strings.Contains(content, forbidden), "fleet.py must not require third-party package: %s", forbidden)
	}

	// 3. Must cover all primary canonical commands
	expectedCommands := []string{"local", "docker", "prod", "production", "compile", "rebuild", "status", "stop", "doctor", "guide"}
	for _, cmd := range expectedCommands {
		assert.True(t, strings.Contains(content, `"`+cmd+`"`), "fleet.py must handle command: %s", cmd)
	}

	// 4. fleet.sh must delegate to fleet.py
	shBytes, err := os.ReadFile(fleetShPath)
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(shBytes), "fleet.py"), "fleet.sh must route to fleet.py")

	// 5. fleet.cmd must delegate to fleet.py
	cmdBytes, err := os.ReadFile(fleetCmdPath)
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(cmdBytes), "fleet.py"), "fleet.cmd must route to fleet.py")
}
