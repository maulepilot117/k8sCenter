package ai

import (
	"bytes"
	"slices"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestProjectToolScope(t *testing.T) {
	d, src := projectionFixture("balanced", "object", []byte(projectionPod))
	d.Scope.Tools = []string{"metadata"}
	d.Scope.MaxBytes = 2048
	src.Scope = cloneScope(d.Scope)
	tools := NativeTools()
	tool := tools[slices.IndexFunc(tools, func(t Tool) bool { return t.ID == "metadata" })]
	e, err := ProjectTool(d, tool, src, 2048)
	if err != nil || bytes.Contains(e.Sanitized, []byte("status")) || !bytes.Contains(e.Sanitized, []byte("uid1")) {
		t.Fatal(string(e.Sanitized), err)
	}
	if _, err := ProjectTool(d, tool, src, 1); err == nil {
		t.Fatal("remaining budget ignored")
	}
	src.Scope.MaxBytes = 1
	if _, err := ProjectTool(d, tool, src, 2048); err == nil {
		t.Fatal("source scope replaced")
	}
	if !slices.Contains(d.Scope.Fields, "status") {
		t.Fatal("mutated original scope")
	}
}

func TestCollectionAuthorization(t *testing.T) {
	if _, _, err := (&Service{}).AuthorizeCollection(t.Context(), contract.Scope{}, ToolRef{}); err == nil {
		t.Fatal("accepted missing identity")
	}
}

func TestTruncatedLogEvidence(t *testing.T) {
	d, src := projectionFixture("balanced", "logs", nil)
	d.Scope.Tools = []string{"logs"}
	src.Scope = cloneScope(d.Scope)
	src.Complete = false
	src.Truncated = true
	tool := Tool{ID: "logs", Kind: "logs", Field: "logs", MaxBytes: 65536}
	e, err := ProjectTool(d, tool, src, 4096)
	if err != nil || e.Available || !e.Truncated || !e.Incomplete || e.ID == "" || len(e.Sanitized) != 0 {
		t.Fatal(e, err)
	}
	src.Raw = []byte("partial")
	if _, err := ProjectTool(d, tool, src, 4096); err == nil {
		t.Fatal("accepted partial text")
	}
}
