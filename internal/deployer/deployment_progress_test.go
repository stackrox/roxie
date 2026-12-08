package deployer

import (
	"bytes"
	"strings"
	"testing"

	log "github.com/stackrox/roxie/internal/logger"
)

func TestReportDeploymentProgress(t *testing.T) {
	var output bytes.Buffer
	previousLogger := log.SetDefault(log.NewWithWriter(&output))
	t.Cleanup(func() {
		log.SetDefault(previousLogger)
	})

	seen := make(map[string]deploymentProgress)

	updated, err := reportDeploymentProgress("admission-control|3||\n", seen)
	if err != nil {
		t.Fatalf("reporting initial deployment state: %v", err)
	}
	if !updated {
		t.Fatal("expected initial deployment state to be reported")
	}
	if !strings.Contains(output.String(), "created (0/3 replicas ready)") {
		t.Fatalf("initial log should show zero ready out of three desired replicas, got %q", output.String())
	}

	output.Reset()
	updated, err = reportDeploymentProgress("admission-control|3|1|0\n", seen)
	if err != nil {
		t.Fatalf("reporting ready replica update: %v", err)
	}
	if !updated || !strings.Contains(output.String(), "progressing (1/3 replicas ready)") {
		t.Fatalf("expected ready count to be reported against desired replicas, updated=%t log=%q", updated, output.String())
	}

	// An available-count change without a ready-count change should update state
	// without being misreported as new readiness progress.
	output.Reset()
	updated, err = reportDeploymentProgress("admission-control|3|1|1\n", seen)
	if err != nil {
		t.Fatalf("reporting available replica update: %v", err)
	}
	if !updated {
		t.Fatal("expected available replica state change to be recorded")
	}
	if strings.Contains(output.String(), "progressing") {
		t.Fatalf("unchanged ready count should not be reported as new progress, got %q", output.String())
	}

	output.Reset()
	updated, err = reportDeploymentProgress("admission-control|3|3|3\n", seen)
	if err != nil {
		t.Fatalf("reporting available deployment: %v", err)
	}
	if !updated || !strings.Contains(output.String(), "is available (3/3 replicas)") {
		t.Fatalf("expected deployment availability to be reported, updated=%t log=%q", updated, output.String())
	}
}
