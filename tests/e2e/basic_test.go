//go:build e2e
// +build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDeployBothSimple tests deploying both components together (simplest scenario)
func TestDeployBothSimple(t *testing.T) {
	registerClusterDumpAndCleanup(t)

	// Create temporary envrc file
	envrcFile, err := os.CreateTemp(t.TempDir(), ".envrc.roxie-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp envrc: %v", err)
	}
	envrcPath := envrcFile.Name()
	envrcFile.Close()

	t.Log("=== Deploying both components together ===")
	args := append([]string{roxieBinary, "deploy", "--early-readiness", "both", "--envrc", envrcPath}, commonDeployArgs...)
	runCommand(t, deployTimeout*2, nil, args...)

	// Verify namespaces exist and have managed-by labels
	t.Log("Verifying namespace: acs-central")
	verifyNamespaceExists(t, centralNamespace)
	verifyNamespaceHasLabel(t, centralNamespace, "app.kubernetes.io/managed-by", "roxie")

	t.Log("Verifying namespace: acs-sensor")
	verifyNamespaceExists(t, sensorNamespace)
	verifyNamespaceHasLabel(t, sensorNamespace, "app.kubernetes.io/managed-by", "roxie")

}

// TestDetachedPortForwarding tests the detached port-forwarding mode for central.
func TestDetachedPortForwarding(t *testing.T) {
	registerClusterDumpAndCleanup(t)

	envrcFile, err := os.CreateTemp(t.TempDir(), ".envrc.roxie-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp envrc: %v", err)
	}
	envrcPath := envrcFile.Name()
	envrcFile.Close()

	t.Log("=== Deploying central without exposure and with port-forwarding and envrc ===")
	args := append([]string{roxieBinary, "deploy", "--early-readiness", "central", "--exposure=none", "--port-forwarding", "--envrc", envrcPath}, commonDeployArgs...)
	runCommand(t, deployTimeout, nil, args...)

	env := loadEnvrcFile(t, envrcPath)
	pidStr, ok := env["ROXIE_PORT_FORWARD_PID"]
	require.True(t, ok, "ROXIE_PORT_FORWARD_PID not set in envrc")
	pid, err := strconv.Atoi(pidStr)
	require.NoError(t, err, "ROXIE_PORT_FORWARD_PID is not a valid integer: %s", pidStr)
	t.Logf("Port-forward PID: %d", pid)

	require.NoError(t, syscall.Kill(pid, 0), "Port-forward process (PID %d) does not exist", pid)

	endpoint, ok := env["API_ENDPOINT"]
	require.True(t, ok, "API_ENDPOINT not set in envrc")
	require.True(t, strings.HasPrefix(endpoint, "127.0.0.1:"),
		"Expected localhost endpoint, got: %s", endpoint)

	caCertFile, ok := env["ROX_CA_CERT_FILE"]
	require.True(t, ok, "ROX_CA_CERT_FILE not set in envrc")

	testCentralAPI(t, endpoint, caCertFile)

	// Verify port-forward cleanup by checking the port is free after teardown.
	// This assertion depends on teardown having run, so we keep it explicit
	// rather than relying on t.Cleanup ordering.
	t.Log("=== Cleaning up ===")
	runCommand(t, teardownTimeout, env, teardownCommandArgs("central")...)

	waitForPortFree(t, endpoint)
}

// TestShellRecreatesPortForwarding verifies that 'roxie shell' re-creates the port-forwarding
// for a Central deployed without exposure, after the port-forward started by 'roxie deploy' is
// gone. This is checked both for 'roxie shell -- <cmd>' (port-forward lives as long as the
// command) and for 'roxie shell --eval' (detached port-forward, which 'roxie teardown' must
// clean up).
func TestShellRecreatesPortForwarding(t *testing.T) {
	registerClusterDumpAndCleanup(t)

	tempDir := t.TempDir()
	envrcPath := filepath.Join(tempDir, ".envrc.deploy")

	// Deliberately not passing --port-forwarding: port-forwarding shall be enabled
	// implicitly because Central is not exposed.
	t.Log("=== Deploying central without exposure ===")
	args := append([]string{
		roxieBinary,
		"deploy",
		"--early-readiness",
		"central",
		"--exposure=none",
		"--envrc=" + envrcPath,
		"--set=central.spec.scannerV4.scannerComponent=Disabled",
	},
		commonDeployArgs...)
	runCommand(t, deployTimeout, nil, args...)

	deployEnv := loadEnvrcFile(t, envrcPath)
	deployPID := requirePortForwardPID(t, deployEnv)
	deployEndpoint := deployEnv["API_ENDPOINT"]
	require.True(t, strings.HasPrefix(deployEndpoint, "127.0.0.1:"),
		"Expected localhost endpoint after deploy, got: %s", deployEndpoint)

	t.Logf("=== Killing port-forward started by deploy (PID %d) ===", deployPID)
	require.NoError(t, syscall.Kill(deployPID, syscall.SIGTERM), "Failed to kill port-forward process %d", deployPID)
	waitForPortFree(t, deployEndpoint)

	t.Log("=== Running a command via roxie shell to verify port-forwarding on the fly ===")
	shellCmdArgs := append([]string{roxieBinary, "shell"}, commonArgs...)
	shellCmdArgs = append(shellCmdArgs, "--", "sh", "-c", pingCentralScript)
	shellCmdOutput := strings.TrimSpace(runCommandWithOutput(t, 2*time.Minute, nil, shellCmdArgs...))
	// The script prints the endpoint as its last line.
	shellCmdEndpoint := shellCmdOutput[strings.LastIndex(shellCmdOutput, "\n")+1:]
	require.True(t, strings.HasPrefix(shellCmdEndpoint, "127.0.0.1:"),
		"Expected localhost endpoint in roxie shell, got: %q", shellCmdEndpoint)
	// Without --eval, roxie shell must stop its port-forward once the command has exited.
	waitForPortFree(t, shellCmdEndpoint)

	t.Log("=== Running roxie shell --eval to re-create port-forwarding ===")
	shellArgs := append([]string{roxieBinary, "shell", "--eval"}, commonArgs...)
	exports := runCommandWithOutput(t, 2*time.Minute, nil, shellArgs...)
	shellEnvrcPath := filepath.Join(tempDir, ".envrc.shell")
	require.NoError(t, os.WriteFile(shellEnvrcPath, []byte(exports), 0o600), "Failed to write shell exports")
	shellEnv := loadEnvrcFile(t, shellEnvrcPath)

	shellPID := requirePortForwardPID(t, shellEnv)
	shellEndpoint := shellEnv["API_ENDPOINT"]
	require.True(t, strings.HasPrefix(shellEndpoint, "127.0.0.1:"),
		"Expected localhost endpoint from roxie shell, got: %s", shellEndpoint)
	caCertFile, ok := shellEnv["ROX_CA_CERT_FILE"]
	require.True(t, ok, "ROX_CA_CERT_FILE not exported by roxie shell")
	t.Logf("roxie shell started port-forward with PID %d at %s", shellPID, shellEndpoint)

	testCentralAPI(t, shellEndpoint, caCertFile)

	// Teardown is expected to kill the port-forward referenced by ROXIE_PORT_FORWARD_PID.
	t.Log("=== Tearing down central ===")
	runCommand(t, teardownTimeout, shellEnv, teardownCommandArgs("central")...)
	waitForPortFree(t, shellEndpoint)
}

func requirePortForwardPID(t *testing.T, env map[string]string) int {
	t.Helper()
	pidStr, ok := env["ROXIE_PORT_FORWARD_PID"]
	require.True(t, ok, "ROXIE_PORT_FORWARD_PID not set")
	pid, err := strconv.Atoi(pidStr)
	require.NoError(t, err, "ROXIE_PORT_FORWARD_PID is not a valid integer: %s", pidStr)
	return pid
}
