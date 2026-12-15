//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stackrox/roxie/internal/helm"
	"github.com/stackrox/roxie/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deployTimeout         = 30 * time.Minute
	operatorDeployTimeout = 10 * time.Minute
	teardownTimeout       = 10 * time.Minute

	operatorDeploymentName   = "rhacs-operator-controller-manager"
	operatorSystemNamespace  = "rhacs-operator-system"
	operatorCentralNamespace = "rhacs-operator-central"
	operatorSensorNamespace  = "rhacs-operator-sensor"
	olmControllerNamespace   = "openshift-operator-lifecycle-manager"

	centralNamespace = "acs-central"
	sensorNamespace  = "acs-sensor"
	sharedNamespace  = "stackrox"
)

// pingCentralScript is a shell script meant to be run inside 'roxie shell'. It verifies that
// Central is reachable at $API_ENDPOINT, validating Central's TLS certificate against
// $ROX_CA_CERT_FILE, and prints $API_ENDPOINT to stdout.
const pingCentralScript = `set -eu
curl -fsS -o /dev/null --cacert "$ROX_CA_CERT_FILE" \
  --connect-to "central.stackrox.svc:443:$API_ENDPOINT" https://central.stackrox.svc/v1/ping
echo "$API_ENDPOINT"`

var (
	commonArgs       = []string{"--skip-user-config"}
	commonDeployArgs = append(deployArgsFromEnv(), commonArgs...)

	roxieBinary = "roxie"
)

func deployArgsFromEnv() []string {
	// Adding crsIssueRetries here because for some reason it sometimes takes
	// a really long time until Central's endpoint is happy and accepts
	// CRS issue requests.
	// Needs to be debugged separately, why it is taking so long.
	args := []string{"--set=securedCluster.crsIssueRetries=30"}
	profile := os.Getenv("ROXIE_RESOURCE_PROFILE")
	if profile == "" {
		profile = "small"
	}
	args = append(args, "--resources="+profile)
	return args
}

func teardownCommandArgs(args ...string) []string {
	commandArgs := []string{roxieBinary, "teardown"}
	commandArgs = append(commandArgs, commonArgs...)
	return append(commandArgs, args...)
}

func registerClusterDumpAndCleanup(t *testing.T) {
	t.Helper()
	ensureCleanCluster(t)
	dumpClusterStateOnFailure(t)
}

func ensureCleanCluster(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		assert.NoError(t, teardownAllDeployments(), "Failed to tear down deployments")

		for _, tc := range []struct {
			component  string
			namespace  string
			deployment string
		}{
			{"Central", centralNamespace, "central"},
			{"Central", sharedNamespace, "central"},
			{"SecuredCluster", sensorNamespace, "sensor"},
			{"SecuredCluster", sharedNamespace, "sensor"},
			{"Operator", operatorSystemNamespace, operatorDeploymentName},
			{"Operator", operatorCentralNamespace, operatorDeploymentName},
			{"Operator", operatorSensorNamespace, operatorDeploymentName},
		} {
			assert.False(t, doesDeploymentExist(t, tc.namespace, tc.deployment),
				"%s should not exist in %s after teardown", tc.component, tc.namespace)
		}
	})
}

func teardownAllDeployments() error {
	fmt.Println("=== Tearing down all deployments ===")

	ctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
	defer cancel()

	// Teardown standard deployments
	// Teardown "both" components to keep operator running.
	// This will be improved once the automatic discovery for teardown lands.
	teardownArgs := teardownCommandArgs("both")
	cmd := exec.CommandContext(ctx, teardownArgs[0], teardownArgs[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Warning: teardown command failed: %w", err)
	}

	// Teardown single-namespace deployments
	ctx, cancel = context.WithTimeout(context.Background(), teardownTimeout)
	defer cancel()
	teardownArgs = teardownCommandArgs("--single-namespace")
	cmd = exec.CommandContext(ctx, teardownArgs[0], teardownArgs[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Warning: teardown --single-namespace command failed: %w", err)
	}

	fmt.Println("=== All deployments have been torn down ===")
	return nil
}

func skipUnlessOLM(t *testing.T) {
	t.Helper()
	if os.Getenv("SKIP_OLM_TESTS") != "" {
		t.Skip("SKIP_OLM_TESTS is set")
	}
}

// detectClusterType returns the type of the current cluster, as detected by "roxie env".
func detectClusterType() (types.ClusterType, error) {
	cmd := exec.Command(roxieBinary, "env")
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("running roxie env: %w", err)
	}

	for line := range strings.Lines(string(output)) {
		value, found := strings.CutPrefix(line, "Cluster Type:")
		if !found {
			continue
		}
		clusterType := strings.TrimSpace(value)
		for _, ct := range types.AllClusterTypes() {
			if ct.String() == clusterType {
				return ct, nil
			}
		}
		return "", fmt.Errorf("unknown cluster type %q in roxie env output", clusterType)
	}
	return "", errors.New("no cluster type found in roxie env output")
}

func requireBinary(name string) error {
	_, err := exec.LookPath(name)
	return err
}

func requireKubeContext() (string, error) {
	cmd := exec.Command("kubectl", "config", "current-context")
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("no kubectl context available: %w", err)
	}

	ctx := strings.TrimSpace(string(output))
	if ctx == "" {
		return "", fmt.Errorf("kubectl context is empty")
	}

	return ctx, nil
}

func runCommandPrefixed(t *testing.T, prefix string, timeout time.Duration, env map[string]string, args ...string) error {
	t.Helper()
	_, err := runCommandPrefixedWithOutput(t, prefix, timeout, env, args...)
	return err
}

// runCommandPrefixedWithOutput is like runCommandPrefixed, but additionally returns the
// command's stdout.
func runCommandPrefixedWithOutput(t *testing.T, prefix string, timeout time.Duration, env map[string]string, args ...string) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, args[0], args[1:]...)

	// Set environment
	if env != nil {
		cmd.Env = os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
		}
	}

	// Stream output to both test log and buffers
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &testWriter{t: t, prefix: fmt.Sprintf("[%sstdout] ", prefix), buf: &stdout}
	cmd.Stderr = &testWriter{t: t, prefix: fmt.Sprintf("[%sstderr] ", prefix), buf: &stderr}

	t.Logf("Running: %s", strings.Join(args, " "))

	err := cmd.Run()
	return stdout.String(), err
}

func runCommand(t *testing.T, timeout time.Duration, env map[string]string, args ...string) {
	t.Helper()
	err := runCommandPrefixed(t, "", timeout, env, args...)
	if err != nil {
		t.Fatalf("Command failed: %v", err)
	}
	t.Log("Command completed successfully")
}

// runCommandWithOutput runs the given command, fails the test if it fails and returns its stdout.
func runCommandWithOutput(t *testing.T, timeout time.Duration, env map[string]string, args ...string) string {
	t.Helper()
	stdout, err := runCommandPrefixedWithOutput(t, "", timeout, env, args...)
	if err != nil {
		t.Fatalf("Command failed: %v", err)
	}
	t.Log("Command completed successfully")
	return stdout
}

// waitForPortFree asserts that the given local endpoint (host:port) becomes bindable,
// i.e. that the process which was listening on it (e.g. a port-forward) is gone.
//
// We can't use kill(pid, 0) because CI containers often lack a proper init to reap
// zombies, causing the check to pass for dead processes. Binding to the
// port works because even zombies release their file descriptors.
func waitForPortFree(t *testing.T, endpoint string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		ln, err := net.Listen("tcp", endpoint)
		if err != nil {
			return false
		}
		ln.Close()
		return true
	}, 10*time.Second, 200*time.Millisecond, "Port %s should be free", endpoint)
}

// testWriter writes to both test log and a buffer
type testWriter struct {
	t      *testing.T
	prefix string
	buf    *bytes.Buffer
}

func (w *testWriter) Write(p []byte) (n int, err error) {
	// Write to buffer
	n, err = w.buf.Write(p)
	if err != nil {
		return n, err
	}

	// Also log each line to test output
	lines := bytes.Split(p, []byte("\n"))
	for _, line := range lines {
		if len(line) > 0 {
			w.t.Logf("%s%s", w.prefix, string(line))
		}
	}

	return n, nil
}

func verifyNamespaceExists(t *testing.T, namespace string) {
	t.Helper()

	cmd := exec.Command("kubectl", "get", "namespace", namespace)
	if err := cmd.Run(); err != nil {
		t.Fatalf("Namespace %s does not exist", namespace)
	}

	t.Logf("✓ Namespace %s exists", namespace)
}

func verifyNamespaceHasLabel(t *testing.T, namespace, key, value string) {
	t.Helper()

	cmd := exec.Command("kubectl", "get", "namespace", namespace,
		"-o", "jsonpath={.metadata.labels}")
	output, err := cmd.Output()
	require.NoError(t, err, "Failed to retrieve labels for namespace %s", namespace)

	var labels map[string]string
	err = json.Unmarshal(output, &labels)
	require.NoError(t, err, "JSON unmarshalling of namespace labels failed")

	actualValue := labels[key]
	assert.Equal(t, value, actualValue, "Namespace %s is missing the correct label for %s", namespace, key)
}

func doesDeploymentExist(t *testing.T, namespace string, name string) bool {
	t.Helper()

	cmd := exec.Command("kubectl", "-n", namespace, "get", "deployments", "-o", "name")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("Failed to get deployments in namespace %s: %v", namespace, err)
	}
	return strings.Contains(string(output), name)
}

// loadEnvrcFile sources the envrc file in a real shell and returns the
// exported variables.
func loadEnvrcFile(t *testing.T, path string) map[string]string {
	t.Helper()

	// Extract shell's environment after loading roxie's envrc file.
	cmd := exec.Command("sh", "-c", `. "$1" >&2 && env`, "sh", path)
	out, err := cmd.Output()
	require.NoError(t, err, "Failed to source envrc file %s", path)

	// Collect the environment set by the shell.
	env := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			env[parts[0]] = parts[1]
		}
	}
	return env
}

func verifyCentralInstalled(t *testing.T, namespace string) {
	t.Helper()

	if !doesDeploymentExist(t, namespace, "central") {
		t.Fatalf("Central is not installed in namespace %s", namespace)
	}
}

func verifySecuredClusterInstalled(t *testing.T, namespace string) {
	t.Helper()

	if !doesDeploymentExist(t, namespace, "sensor") {
		t.Fatalf("Secured cluster is not installed in namespace %s", namespace)
	}
}

var clusterDumpNamespaces = []string{
	olmControllerNamespace,
	operatorSystemNamespace,
	operatorCentralNamespace,
	operatorSensorNamespace,
	centralNamespace,
	sensorNamespace,
	sharedNamespace,
}

func dumpClusterStateOnFailure(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		dumpClusterResources(t)
	})
}

func dumpClusterResources(t *testing.T) {
	t.Helper()
	fmt.Fprintf(os.Stderr, "=== CLUSTER RESOURCE DUMP (test %s failed) ===\n", t.Name())

	runKubectlDump("get", "namespaces")

	for _, ns := range clusterDumpNamespaces {
		fmt.Fprintf(os.Stderr, "--- Namespace: %s ---\n", ns)
		runKubectlDump("get", "pods", "-n", ns, "-o", "wide")
		runKubectlDump("describe", "pods", "-n", ns)
		runKubectlDump("get", "deployments", "-n", ns, "-o", "wide")
		runKubectlDump("describe", "deployments", "-n", ns)
		runKubectlDump("get", "daemonsets", "-n", ns, "-o", "wide")
		runKubectlDump("describe", "daemonsets", "-n", ns)
		runKubectlDump("get", "events", "-n", ns, "--sort-by=.lastTimestamp")
		dumpLogsForFailingPods(ns)
	}

	dumpACSCustomResources()
	dumpOLMResources()

	fmt.Fprintln(os.Stderr, "=== END CLUSTER RESOURCE DUMP ===")
}

func dumpACSCustomResources() {
	fmt.Fprintln(os.Stderr, "--- ACS Custom Resources ---")
	for _, ns := range clusterDumpNamespaces {
		runKubectlDump("get", "centrals.platform.stackrox.io", "-n", ns, "-o", "yaml")
		runKubectlDump("get", "securedclusters.platform.stackrox.io", "-n", ns, "-o", "yaml")
	}
}

func dumpOLMResources() {
	cmd := exec.Command("kubectl", "api-resources", "--api-group=operators.coreos.com", "-o", "name")
	output, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(output)) == "" {
		fmt.Fprintln(os.Stderr, "[dump] OLM not installed, skipping OLM resource dump")
		return
	}

	fmt.Fprintln(os.Stderr, "--- OLM Resources ---")
	runKubectlDump("get", "subscriptions.operators.coreos.com", "-n", operatorSystemNamespace, "-o", "wide")
	runKubectlDump("describe", "subscriptions.operators.coreos.com", "-n", operatorSystemNamespace)
	runKubectlDump("get", "installplans.operators.coreos.com", "-n", operatorSystemNamespace, "-o", "wide")
	runKubectlDump("describe", "installplans.operators.coreos.com", "-n", operatorSystemNamespace)
	runKubectlDump("get", "catalogsources.operators.coreos.com", "-n", operatorSystemNamespace, "-o", "wide")
	runKubectlDump("describe", "catalogsources.operators.coreos.com", "-n", operatorSystemNamespace)
	runKubectlDump("get", "clusterserviceversions.operators.coreos.com", "-n", operatorSystemNamespace, "-o", "wide")
	runKubectlDump("describe", "clusterserviceversions.operators.coreos.com", "-n", operatorSystemNamespace)
	runKubectlDump("get", "operatorgroups.operators.coreos.com", "-n", operatorSystemNamespace, "-o", "wide")
	runKubectlDump("describe", "operatorgroups.operators.coreos.com", "-n", operatorSystemNamespace)
}

func runKubectlDump(args ...string) {
	fmt.Fprintf(os.Stderr, "## kubectl %s\n", strings.Join(args, " "))
	cmd := exec.Command("kubectl", args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "kubectl failed: %v\n", err)
	}
	fmt.Fprintln(os.Stderr)
}

type containerRestartStatus struct {
	RestartCount int32 `json:"restartCount"`
}

type podSummary struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		Phase                      string                   `json:"phase"`
		ContainerStatuses          []containerRestartStatus `json:"containerStatuses"`
		InitContainerStatuses      []containerRestartStatus `json:"initContainerStatuses"`
		EphemeralContainerStatuses []containerRestartStatus `json:"ephemeralContainerStatuses"`
	} `json:"status"`
}

type podSummaryList struct {
	Items []podSummary `json:"items"`
}

func (pod podSummary) restartCount() int32 {
	var total int32
	for _, status := range pod.Status.ContainerStatuses {
		total += status.RestartCount
	}
	for _, status := range pod.Status.InitContainerStatuses {
		total += status.RestartCount
	}
	for _, status := range pod.Status.EphemeralContainerStatuses {
		total += status.RestartCount
	}
	return total
}

func shouldDumpPodLogs(phase string, restartCount int32) bool {
	return (phase != "Running" && phase != "Succeeded") || restartCount > 0
}

func dumpLogsForFailingPods(namespace string) {
	cmd := exec.Command("kubectl", "get", "pods", "-n", namespace, "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[dump] failed to list pods in %s: %v\n", namespace, err)
		return
	}

	var pods podSummaryList
	if err := json.Unmarshal(output, &pods); err != nil {
		fmt.Fprintf(os.Stderr, "[dump] failed to parse pods in %s: %v\n", namespace, err)
		return
	}

	for _, pod := range pods.Items {
		restartCount := pod.restartCount()
		fmt.Fprintf(
			os.Stderr,
			"[dump] pod %s/%s (phase=%s, restarts=%d)\n",
			namespace,
			pod.Metadata.Name,
			pod.Status.Phase,
			restartCount,
		)
		if !shouldDumpPodLogs(pod.Status.Phase, restartCount) {
			continue
		}
		fmt.Fprintf(
			os.Stderr,
			"[dump] logs for pod %s/%s (phase=%s):\n",
			namespace,
			pod.Metadata.Name,
			pod.Status.Phase,
		)
		runKubectlDump("logs", "-n", namespace, pod.Metadata.Name, "--all-containers", "--tail=100")
		runKubectlDump(
			"logs",
			"-n",
			namespace,
			pod.Metadata.Name,
			"--all-containers",
			"--previous",
			"--ignore-errors=true",
			"--tail=50",
		)
	}
}

func testCentralAPI(t *testing.T, endpoint, caCertFile string) {
	t.Helper()

	caCert, err := os.ReadFile(caCertFile)
	require.NoError(t, err, "Failed to read CA cert file: %s", caCertFile)
	certPool := x509.NewCertPool()
	require.True(t, certPool.AppendCertsFromPEM(caCert), "Failed to parse CA certificate")

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    certPool,
				ServerName: "central.stackrox.svc",
			},
		},
	}
	resp, err := client.Get(fmt.Sprintf("https://%s/v1/ping", endpoint))
	require.NoError(t, err, "Failed to reach Central via %s", endpoint)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "Central API returned unexpected status")
	t.Logf("Central at %s responded with status: %d", endpoint, resp.StatusCode)
}

func verifyHelmReleaseExists(t *testing.T, ctx context.Context, releaseName, namespace string) {
	t.Helper()

	releases, err := helm.ListByPrefix(ctx, releaseName, namespace)
	require.NoError(t, err, "listing Helm releases in namespace %s", namespace)
	if !slices.ContainsFunc(releases, func(r helm.Release) bool { return r.Name == releaseName }) {
		t.Fatalf("Helm release %s does not exist in namespace %s", releaseName, namespace)
	}
}

func verifyHelmReleaseNotExists(t *testing.T, ctx context.Context, releaseName, namespace string) {
	t.Helper()

	releases, err := helm.ListByPrefix(ctx, releaseName, namespace)
	require.NoError(t, err, "listing Helm releases in namespace %s", namespace)
	if slices.ContainsFunc(releases, func(r helm.Release) bool { return r.Name == releaseName }) {
		t.Fatalf("Helm release %s already exists in namespace %s", releaseName, namespace)
	}
}

func verifyAnnotation(t *testing.T, resourceType, resourceName, namespace, annotationKey, expectedValue string) {
	t.Helper()

	cmd := exec.Command("kubectl", "get", resourceType, resourceName, "-n", namespace, "-o", "jsonpath={.metadata.annotations}")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("Failed to get annotation %s on %s/%s in namespace %s: %v", annotationKey, resourceType, resourceName, namespace, err)
	}

	annotations := make(map[string]string)
	err = json.Unmarshal(output, &annotations)
	if err != nil {
		t.Fatalf("Failed to unmarshal JSON: %v", err)
	}

	currentValue := annotations[annotationKey]
	if currentValue != expectedValue {
		t.Fatalf("Annotation %s on %s/%s has incorrect value. Expected: %s, Got: %s", annotationKey, resourceType, resourceName, expectedValue, currentValue)
	}

	t.Logf("✓ Annotation %s=%s verified on %s/%s", annotationKey, expectedValue, resourceType, resourceName)
}

func verifyOperatorDeploymentExists(t *testing.T, namespace string) {
	t.Helper()

	require.Truef(t, doesDeploymentExist(t, namespace, operatorDeploymentName),
		"Operator deployment not found in namespace %s", namespace)

	cmd := exec.Command("kubectl", "get", "deployment", operatorDeploymentName, "-n", namespace,
		"-o", "jsonpath={.status.readyReplicas}")
	output, err := cmd.Output()
	require.NoErrorf(t, err, "Failed to check operator readiness in namespace %s", namespace)

	readyReplicas := strings.TrimSpace(string(output))
	require.Truef(t, readyReplicas != "" && readyReplicas != "0",
		"Operator deployment in namespace %s has no ready replicas", namespace)

	t.Logf("✓ Operator deployed and ready in namespace %s (%s replicas)", namespace, readyReplicas)
}

func verifyOperatorNotInNamespace(t *testing.T, namespace string) {
	t.Helper()

	cmd := exec.Command("kubectl", "get", "namespace", namespace)
	if err := cmd.Run(); err != nil {
		t.Logf("✓ No operator in %s (namespace does not exist)", namespace)
		return
	}

	require.Falsef(t, doesDeploymentExist(t, namespace, operatorDeploymentName),
		"Operator deployment should not exist in namespace %s", namespace)

	t.Logf("✓ No operator in namespace %s", namespace)
}

func verifyOperatorVersion(t *testing.T, namespace, expectedTag string) {
	t.Helper()

	cmd := exec.Command("kubectl", "get", "deployment", operatorDeploymentName, "-n", namespace,
		"-o", "jsonpath={.spec.template.spec.containers[0].image}")
	output, err := cmd.Output()
	require.NoErrorf(t, err, "Failed to get operator image in namespace %s", namespace)

	image := strings.TrimSpace(string(output))
	actualTag := image[strings.LastIndex(image, ":")+1:]
	assert.Equalf(t, expectedTag, actualTag, "Operator image tag mismatch in namespace %s", namespace)
	t.Logf("✓ Operator image in namespace %s: %s", namespace, image)
}

func verifyOperatorDeploymentEnvVar(t *testing.T, namespace, envName, expectedValue string) {
	t.Helper()

	jsonpath := fmt.Sprintf(
		`{.spec.template.spec.containers[?(@.name=="manager")].env[?(@.name=="%s")].value}`, envName)
	cmd := exec.Command("kubectl", "get", "deployment", operatorDeploymentName,
		"-n", namespace, "-o", "jsonpath="+jsonpath)
	output, err := cmd.Output()
	require.NoErrorf(t, err, "Failed to get env var %s from operator deployment in %s", envName, namespace)

	actualValue := strings.TrimSpace(string(output))
	assert.Equalf(t, expectedValue, actualValue,
		"Operator deployment env var %s mismatch in %s", envName, namespace)
	t.Logf("✓ Operator deployment in %s has %s=%q", namespace, envName, actualValue)
}
