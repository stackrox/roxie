//go:build e2e
// +build e2e

package e2e

import (
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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

	// On OpenShift, deploy Central through route exposure: the mode CI
	// clusters of the stackrox deployments use, so keep it covered here.
	clusterType, err := detectClusterType()
	require.NoError(t, err, "Failed to detect cluster type")
	routeExposure := clusterType.IsOpenShift()
	var exposureArgs []string
	if routeExposure {
		exposureArgs = []string{"--exposure=route"}
	}

	t.Log("=== Deploying both components together ===")
	args := append([]string{roxieBinary, "deploy", "--early-readiness", "both", "--envrc", envrcPath}, commonDeployArgs...)
	args = append(args, exposureArgs...)
	runCommand(t, deployTimeout*2, nil, args...)

	if routeExposure {
		t.Log("Verifying Central is exposed via the admitted route")
		env := loadEnvrcFile(t, envrcPath)
		endpoint, ok := env["API_ENDPOINT"]
		require.True(t, ok, "API_ENDPOINT not set in envrc")

		routeHost := runKubectlOutput(t, "get", "route", "central", "-n", centralNamespace,
			"-o", "jsonpath={.spec.host}")
		require.NotEmpty(t, routeHost, "Route central has no host")
		require.Equal(t, routeHost+":443", endpoint,
			"Central endpoint must be the route host")

		admitted := runKubectlOutput(t, "get", "route", "central", "-n", centralNamespace,
			"-o", `jsonpath={.status.ingress[?(@.host=="`+routeHost+`")].conditions[?(@.type=="Admitted")].status}`)
		require.Equal(t, "True", admitted, "Route central must be admitted for host %s", routeHost)
	}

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

	// We can't use kill(pid, 0) because CI containers often lack a proper init to reap
	// zombies, causing the check to pass for dead processes. Binding to the
	// port works because even zombies release their file descriptors.
	assert.Eventually(t, func() bool {
		ln, err := net.Listen("tcp", endpoint)
		if err != nil {
			return false
		}
		ln.Close()
		return true
	}, 10*time.Second, 200*time.Millisecond, "Port-forward port %s should be free after teardown", endpoint)
}
