package k8s

import (
	"github.com/kubecenter/kubecenter/internal/store"
	"testing"
)

func TestManagedProbeUsesOnlyEnrollment(t *testing.T) {
	fs := &fakeProbeStore{records: map[string]*store.ClusterRecord{"target": {ID: "target", AuthType: "managed"}}}
	if _, err := newTestProber(fs, nil).ProbeOne(t.Context(), "target"); err != nil || len(fs.updates) != 0 {
		t.Fatal(err, fs.updates)
	}
}
