package velero

import (
	"errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	"testing"
)

func TestBackupPartialPageNeverReplacesInventory(t *testing.T) {
	d := newFakeCluster(t, true).dyn
	calls := 0
	d.PrependReactor("list", "backups", func(a ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if a.GetNamespace() != "tenant" {
			t.Errorf("lost namespace: %v", a.GetNamespace())
		}
		if calls == 2 {
			return true, nil, apierrors.NewForbidden(BackupGVR.GroupResource(), "", errors.New("denied"))
		}
		page := &unstructured.UnstructuredList{}
		page.SetContinue("next")
		page.Items = []unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "new"}}}}
		return true, page, nil
	})
	names := []string{"prior"}
	err := listInto(t.Context(), d, BackupGVR, "tenant", (*unstructured.Unstructured).GetName, &names)
	if !apierrors.IsForbidden(err) || calls != 2 || len(names) != 1 || names[0] != "prior" {
		t.Fatal(names, calls, err)
	}
}
