package scenarios

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	distconf_core "github.com/Bastien-Antigravity/distributed-config/src/core"
	distconf_loader "github.com/Bastien-Antigravity/distributed-config/src/loader"
	"github.com/Bastien-Antigravity/distributed-config/src/secret"
	distconf_utils "github.com/Bastien-Antigravity/distributed-config/src/utils"
	toolbox_messaging "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/messaging"
	watchdog_shipper "github.com/Bastien-Antigravity/watchdog-agent/src/shipper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// resolveDockerDeploymentDir finds the docker-deployment directory relative to this test file.
func resolveDockerDeploymentDir(t *testing.T) string {
	// Starting from current dir, look for docker-deployment in parent dirs
	cwd, err := os.Getwd()
	require.NoError(t, err)

	candidate := filepath.Join(cwd, "..", "..", "..", "docker-deployment")
	absPath, err := filepath.Abs(candidate)
	require.NoError(t, err)

	if _, err := os.Stat(filepath.Join(absPath, "docker-compose.yaml")); err == nil {
		return absPath
	}

	t.Skipf("Sibling docker-deployment repository not present in single-repo CI checkout (%s); skipping scenario", absPath)
	return ""
}

// TestScenario_DockerServiceSlicesIntegrity validates that all dedicated per-service
// YAML slices follow the ecosystem standard: minimal, isolated, valid YAML, and loadable.
func TestScenario_DockerServiceSlicesIntegrity(t *testing.T) {
	deployDir := resolveDockerDeploymentDir(t)
	servicesDir := filepath.Join(deployDir, "modes", "docker", "config", "services")

	expectedSlices := map[string]struct {
		serviceKey string
	}{
		"config-server.yaml":  {serviceKey: "config_server"},
		"tele-remote.yaml":    {serviceKey: "tele_remote"},
		"notif-server.yaml":   {serviceKey: "notif_server"},
		"web-interface.yaml":  {serviceKey: "web_interface"},
		"rag-engine.yaml":     {serviceKey: "rag_engine"},
		"log-server.yaml":     {serviceKey: "log_server"},
		"squad-agent.yaml":    {serviceKey: "squad_agent"},
		"watchdog-agent.yaml": {serviceKey: "watchdog_agent"},
	}

	for filename, meta := range expectedSlices {
		t.Run("Slice_"+filename, func(t *testing.T) {
			filePath := filepath.Join(servicesDir, filename)
			content, err := os.ReadFile(filePath)
			require.NoError(t, err, "Config slice file %s must exist", filename)

			// 1. Must parse as valid YAML
			var node yaml.Node
			err = yaml.Unmarshal(content, &node)
			require.NoError(t, err, "File %s must be valid YAML", filename)

			var rawMap map[string]any
			err = yaml.Unmarshal(content, &rawMap)
			require.NoError(t, err)

			// 2. Must contain common section
			commonVal, hasCommon := rawMap["common"]
			require.True(t, hasCommon, "File %s must contain 'common' section", filename)
			commonMap, ok := commonVal.(map[string]any)
			require.True(t, ok)
			assert.NotEmpty(t, commonMap["name"], "common.name must be set in %s", filename)

			// 3. Must contain capabilities.config_server section
			capsVal, hasCaps := rawMap["capabilities"]
			require.True(t, hasCaps, "File %s must contain 'capabilities' section", filename)
			capsMap, ok := capsVal.(map[string]any)
			require.True(t, ok)

			csVal, hasCS := capsMap["config_server"]
			require.True(t, hasCS, "File %s must contain 'capabilities.config_server' section", filename)
			csMap, ok := csVal.(map[string]any)
			require.True(t, ok)
			assert.NotEmpty(t, csMap["ip"], "capabilities.config_server.ip must be defined in %s", filename)
			assert.NotEmpty(t, csMap["port"], "capabilities.config_server.port must be defined in %s", filename)

			// 4. Dedicated service section check under capabilities or local
			localMap, _ := rawMap["local"].(map[string]any)
			_, hasServiceCap := capsMap[meta.serviceKey]
			_, hasServiceLocal := localMap[meta.serviceKey]
			assert.True(t, hasServiceCap || hasServiceLocal,
				"File %s must define its service key '%s' under capabilities or local", filename, meta.serviceKey)

			// 5. Zero-Knowledge broadcast validation: config-server and web-interface must never expose cross-service secrets
			if filename == "config-server.yaml" {
				forbiddenSecretKeys := []string{"token", "password", "chat_id", "allowed_users"}
				for _, peerCap := range []string{"notif_server", "tele_remote", "timescale_db", "rag_engine"} {
					if peerDoc, ok := capsMap[peerCap].(map[string]any); ok {
						for _, sk := range forbiddenSecretKeys {
							assert.NotContains(t, peerDoc, sk,
								"config-server.yaml capabilities.%s must not broadcast secret key %q", peerCap, sk)
						}
						for k, v := range peerDoc {
							assert.NotContains(t, strings.TrimSpace(strings.ToUpper(toString(v))), "ENC(",
								"config-server.yaml capabilities.%s.%s must not broadcast ENC(...) blob", peerCap, k)
						}
					}
				}
			}
			if filename == "web-interface.yaml" {
				for _, forbidden := range []string{"tele_remote", "notif_server"} {
					if peerDoc, ok := capsMap[forbidden].(map[string]any); ok {
						assert.NotContains(t, peerDoc, "token", "web-interface.yaml must not hold %s secrets", forbidden)
					}
				}
			}

			// 6. Test loading via distributed-config loader
			cfg := distconf_core.NewDefaultConfig()
			cfg.Logger = distconf_utils.EnsureSafeLogger(nil)
			err = distconf_loader.LoadConfigFromFile(cfg, filePath)
			assert.NoError(t, err, "distributed-config loader must successfully load %s", filename)
			assert.NotEmpty(t, cfg.Common.Name)
		})
	}
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// TestScenario_DockerComposeStandardCompliance validates that docker-compose.yaml
// conforms to canonical Docker Mode conventions (127.0.0.2 loopback isolation,
// read-only key/cert mounts, zero CA key / raw key directory mounts, and strict
// Zero-Knowledge global private.pem exclusion for web-interface).
func TestScenario_DockerComposeStandardCompliance(t *testing.T) {
	deployDir := resolveDockerDeploymentDir(t)
	composePath := filepath.Join(deployDir, "docker-compose.yaml")

	content, err := os.ReadFile(composePath)
	require.NoError(t, err)

	var composeMap struct {
		Services map[string]struct {
			Image       string   `yaml:"image"`
			Build       any      `yaml:"build"`
			Ports       []string `yaml:"ports"`
			Volumes     []string `yaml:"volumes"`
			Environment []string `yaml:"environment"`
		} `yaml:"services"`
		Networks map[string]any `yaml:"networks"`
		Volumes  map[string]any `yaml:"volumes"`
	}

	err = yaml.Unmarshal(content, &composeMap)
	require.NoError(t, err, "docker-compose.yaml must be valid YAML")

	// 1. Required core services
	requiredServices := []string{
		"tele-remote",
		"notif-server",
		"web-interface",
		"config-server",
		"log-server",
		"rag-engine",
		"nats-server",
		"timescale-db",
	}

	for _, svc := range requiredServices {
		_, exists := composeMap.Services[svc]
		assert.True(t, exists, "Service %s must be declared in docker-compose.yaml", svc)
	}

	// 2. Secret mount hardening & Zero-Knowledge boundary for web-interface
	for svcName, svc := range composeMap.Services {
		for _, v := range svc.Volumes {
			assert.NotContains(t, v, "ca.key", "Service %s must NEVER mount CA private key: %s", svcName, v)
			if strings.Contains(v, ".pem") || strings.Contains(v, ".crt") || strings.Contains(v, ".key") {
				assert.True(t, strings.HasSuffix(v, ":ro"),
					"Service %s cryptographic mount must be read-only (:ro): %s", svcName, v)
			}
			if svcName == "web-interface" {
				assert.False(t, strings.Contains(v, "private.pem"),
					"Zero-Knowledge Violation: Service web-interface must NOT mount global private.pem (%s)", v)
			}
		}

		// 3. Port bindings must use Docker Mode isolated HOST_IP defaulting to 127.0.0.2
		for _, portMapping := range svc.Ports {
			if strings.Contains(portMapping, "HOST_IP") {
				assert.Contains(t, portMapping, "${HOST_IP:-127.0.0.2}",
					"Port mapping %s in %s should default HOST_IP to 127.0.0.2 to prevent 127.0.0.1 native collisions",
					portMapping, svcName)
			}
		}
	}

	// 4. rag-engine MCP Port Parity and Volume Mounts
	ragSvc, ok := composeMap.Services["rag-engine"]
	require.True(t, ok, "rag-engine must be declared in docker-compose.yaml")

	hasMcpPort := false
	hasDashboardPort := false
	for _, p := range ragSvc.Ports {
		if strings.Contains(p, "8090") {
			hasMcpPort = true
		}
		if strings.Contains(p, "8082") {
			hasDashboardPort = true
		}
	}
	assert.True(t, hasMcpPort, "rag-engine must expose port 8090 for MCP SSE connectivity")
	assert.True(t, hasDashboardPort, "rag-engine must expose port 8082 for RAG dashboard")

	hasWorkspaceMount := false
	hasCacheMount := false
	for _, v := range ragSvc.Volumes {
		if strings.Contains(v, "/workspace") {
			hasWorkspaceMount = true
		}
		if strings.Contains(v, "rag_cache") {
			hasCacheMount = true
		}
	}
	assert.True(t, hasWorkspaceMount, "rag-engine must mount /workspace host notes/codebase")
	assert.True(t, hasCacheMount, "rag-engine must mount .rag_cache volume for state persistence")

	// 5. Verify zero references to ~/.bastien/bin across compose content
	assert.False(t, strings.Contains(string(content), ".bastien/bin"),
		"docker-compose.yaml must not reference .bastien/bin")
}

// TestScenario_DockerCrossPlatformKeyFallback validates that external safe keys
// (outside Git repositories, e.g. in /etc/bastien or ~/.bastien/keys) are used for encryption.
func TestScenario_DockerCrossPlatformKeyFallback(t *testing.T) {
	homeDir, _ := os.UserHomeDir()
	candidatePaths := [][]string{
		{"/etc/bastien/private.pem", "/etc/bastien/public.pem"},
		{filepath.Join(homeDir, ".bastien", "keys", "private.pem"), filepath.Join(homeDir, ".bastien", "keys", "public.pem")},
	}

	var privKeyPath, pubKeyPath string
	for _, pair := range candidatePaths {
		if _, err := os.Stat(pair[0]); err == nil {
			if _, err := os.Stat(pair[1]); err == nil {
				privKeyPath, pubKeyPath = pair[0], pair[1]
				break
			}
		}
	}

	if privKeyPath == "" {
		t.Skip("External key pair not found in /etc/bastien or ~/.bastien/keys; skipping live decryption test")
		return
	}

	// 1. Files must exist and be readable
	privBytes, err := os.ReadFile(privKeyPath)
	require.NoError(t, err, "External private key must exist")
	assert.NotEmpty(t, privBytes)
	pubBytes, err := os.ReadFile(pubKeyPath)
	require.NoError(t, err, "External public key must exist")

	// 2. Cryptographic roundtrip test with external keys
	testSecret := "docker-portable-secret-test-string"
	encVal, err := secret.Encrypt(testSecret, string(pubBytes))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(encVal, "ENC("))

	t.Setenv("BASTIEN_PRIVATE_KEY_PATH", privKeyPath)
	decVal, err := secret.Decrypt(encVal)
	require.NoError(t, err)
	assert.Equal(t, testSecret, decVal, "Decrypted secret must match original using external key")
}

// TestScenario_DockerSlicesTypedStructUnmarshal validates that every Docker mode YAML
// slice unmarshals cleanly into typed Go capability structs (NatsConfig, TimescaleDBCap,
// WatchdogErrorDBCap, and tele_remote string-typed burst_limit).
func TestScenario_DockerSlicesTypedStructUnmarshal(t *testing.T) {
	deployDir := resolveDockerDeploymentDir(t)
	servicesDir := filepath.Join(deployDir, "modes", "docker", "config", "services")

	loadSlice := func(t *testing.T, name string) *distconf_core.Config {
		t.Helper()
		cfg := distconf_core.NewDefaultConfig()
		cfg.Logger = distconf_utils.EnsureSafeLogger(nil)
		err := distconf_loader.LoadConfigFromFile(cfg, filepath.Join(servicesDir, name))
		require.NoError(t, err, "LoadConfigFromFile failed for %s", name)
		return cfg
	}

	t.Run("TeleRemoteBurstLimitStringParsesCleanly", func(t *testing.T) {
		cfg := loadSlice(t, "tele-remote.yaml")
		capMap, ok := cfg.LookupCapabilityMap("tele_remote")
		require.True(t, ok, "tele-remote.yaml must expose capabilities.tele_remote")
		rawBurst, exists := capMap["burst_limit"]
		require.True(t, exists, "tele-remote.yaml must define burst_limit")
		burstStr, isStr := rawBurst.(string)
		require.True(t, isStr, "distributed-config ProcessNode normalizes scalar burst_limit to string")
		parsed, err := strconv.Atoi(strings.TrimSpace(burstStr))
		require.NoError(t, err, "tele-remote.yaml burst_limit must parse as positive int")
		assert.Greater(t, parsed, 0)
	})

	t.Run("WatchdogAndTimescaleCapsUnmarshal", func(t *testing.T) {
		cfg := loadSlice(t, "watchdog-agent.yaml")
		var tsCap watchdog_shipper.TimescaleDBCap
		require.NoError(t, cfg.GetCapability("timescale_db", &tsCap))
		assert.NotEmpty(t, tsCap.IP)
		assert.NotEmpty(t, tsCap.Port)

		var wdCap watchdog_shipper.WatchdogErrorDBCap
		require.NoError(t, cfg.GetCapability("watchdog_agent", &wdCap))
		assert.NotEmpty(t, wdCap.DBName)
		assert.NotEmpty(t, wdCap.BrainID)
	})

	t.Run("NatsConfigUnmarshalsAcrossAllSlices", func(t *testing.T) {
		for _, slice := range []string{
			"config-server.yaml",
			"log-server.yaml",
			"notif-server.yaml",
			"tele-remote.yaml",
			"web-interface.yaml",
			"rag-engine.yaml",
			"squad-agent.yaml",
			"watchdog-agent.yaml",
		} {
			cfg := loadSlice(t, slice)
			var natsCfg toolbox_messaging.NatsConfig
			require.NoError(t, cfg.GetCapability("nats", &natsCfg), "NatsConfig unmarshal failed for %s", slice)
			assert.NotEmpty(t, natsCfg.Servers, "NatsConfig.Servers must resolve for %s", slice)
		}
	})
}
