package monitoring

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBundledDashboardsWithoutGrafana(t *testing.T) {
	w := httptest.NewRecorder()
	(&Handler{}).HandleBundledDashboards(w, httptest.NewRequest(http.MethodGet, "/api/v1/monitoring/dashboards/bundled", nil))
	var response struct {
		Data []struct {
			UID    string
			Panels []struct {
				Type    string
				Targets []struct{ Expr string }
			}
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != 200 {
		t.Fatalf("invalid response %d: %v", w.Code, err)
	}
	want := map[string]int{"cluster-overview": 8, "node-detail": 6, "pod-detail": 5, "deployment-detail": 5, "daemonset-detail": 5, "statefulset-detail": 5, "pvc-detail": 4}
	for _, d := range response.Data {
		key, ok := strings.CutPrefix(d.UID, "kubecenter-")
		if !ok || want[key] != len(d.Panels) || len(d.Panels) == 0 {
			t.Fatalf("unexpected dashboard %q (%d panels)", d.UID, len(d.Panels))
		}
		delete(want, key)
		for _, p := range d.Panels {
			switch p.Type {
			case "gauge", "bargauge", "stat", "timeseries":
			default:
				t.Fatalf("unsupported panel type %q", p.Type)
			}
			if len(p.Targets) == 0 || p.Targets[0].Expr == "" {
				t.Fatalf("%s missing PromQL", d.UID)
			}
		}
	}
	if len(want) > 0 {
		t.Errorf("missing %v", want)
	}
}
