package velero

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/store"
)

func TestAssuranceCursorRechecksVisibility(t *testing.T) {
	a := newAssuranceAPI(t)
	p := a.policy(t, store.ScopeNamespace, "team-a", "")
	a.open(t, p, store.ConditionOverdue, "", nil)
	a.open(t, p, store.ConditionFailed, "", nil)
	hidden := a.policy(t, store.ScopeNamespace, "team-b", "")
	a.open(t, hidden, store.ConditionOverdue, "", nil)
	a.allow("team-a")
	const path = "/velero/assurance/exceptions?limit=1&cursor="
	get := func(token string) ([]AssuranceExceptionView, string) {
		rr := a.get(t, asrAlice, path+token)
		wantStatus(t, rr, http.StatusOK)
		var result struct {
			Data     []AssuranceExceptionView
			Metadata map[string]string
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data, result.Metadata["continue"]
	}
	first, token := get("start")
	if len(first) != 1 || first[0].Subject.Namespace != "team-a" || token == "" {
		t.Fatal(first, token)
	}
	second, next := get(token)
	if len(second) != 1 || second[0].ID == first[0].ID || next != "" {
		t.Fatal(second, next)
	}
	a.allow()
	if rows, token := get(token); len(rows) != 0 || token != "" {
		t.Fatal("stale access")
	}
	for _, invalid := range []string{"bad", "start&offset=0", ""} {
		wantStatus(t, a.get(t, asrAlice, path+invalid), http.StatusBadRequest)
	}
}

func TestDownloadPollingDeadlineAndIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The caller may have less than logsWait left. A request ready
		// before the old 2.5s poll must still be picked up in time.
		ctx, cancel := context.WithTimeout(t.Context(), 2625*time.Millisecond)
		defer cancel()
		c := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
		start := time.Now()
		c.PrependReactor("get", "downloadrequests", func(kt.Action) (bool, runtime.Object, error) {
			req := &unstructured.Unstructured{Object: map[string]any{}}
			if time.Since(start) >= 2400*time.Millisecond {
				req.Object["status"] = map[string]any{"phase": "Processed", "downloadURL": "https://example.test/logs"}
			}
			return true, req, nil
		})
		if got, err := (&Handler{}).requestBackupLogs(ctx, c, "ns", "sample"); err != nil || got != "https://example.test/logs" {
			t.Fatal(got, err, time.Since(start))
		}
	})
	synctest.Test(t, func(t *testing.T) {
		c := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
		h := &Handler{}
		start := time.Now()
		_, err := h.requestBackupLogs(t.Context(), c, "ns", "backup")
		if err != errLogsTimeout || time.Since(start) != logsWait {
			t.Fatal(err, time.Since(start))
		}
		if gets := countVerb(c, "get", "downloadrequests"); gets >= 50 {
			t.Fatal(gets)
		}
		c.PrependReactor("create", "downloadrequests", func(a kt.Action) (bool, runtime.Object, error) {
			req := a.(kt.CreateAction).GetObject().(*unstructured.Unstructured)
			req.SetUID("original")
			return true, req, nil
		})
		processDownloadRequests(c, "https://example.test/logs")
		if s, err := h.requestBackupLogs(t.Context(), c, "ns", "backup"); err == nil || s != "" {
			t.Fatal("accepted a replacement")
		}
	})
}

func TestDownloadURLValidation(t *testing.T) {
	for _, raw := range []string{"", "/relative", "file:///tmp/path", "http://%", "https://example.test/log?sig=a%2Fb", "http://store:9000/log"} {
		c := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
		processDownloadRequests(c, raw)
		s, err := (&Handler{}).requestBackupLogs(t.Context(), c, "ns", "sample")
		if raw == "https://example.test/log?sig=a%2Fb" || raw == "http://store:9000/log" {
			if err != nil || s != raw {
				t.Fatal("download URL changed", err)
			}
		} else if err == nil || s != "" {
			t.Fatal("accepted invalid download URL")
		}
	}
}
