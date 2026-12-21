package helm

import (
	"testing"

	"helm.sh/helm/v4/pkg/kube"
)

// A CLI-installed release is owned by manager "helm"; any other name makes
// every upgrade of it fail with SSA conflicts.
func TestFieldManagerMatchesHelmCLI(t *testing.T) {
	if kube.ManagedFieldsManager != "helm" {
		t.Fatalf("kube.ManagedFieldsManager = %q, want %q", kube.ManagedFieldsManager, "helm")
	}
}
