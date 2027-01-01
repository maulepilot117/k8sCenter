package monitoring

import (
	"encoding/json"
	"net/http"

	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/monitoring/dashboards"
)

// HandleBundledDashboards serves only the embedded definitions used for
// provisioning. Never take executable PromQL from user-edited Grafana panels.
func (h *Handler) HandleBundledDashboards(w http.ResponseWriter, _ *http.Request) {
	entries, err := dashboards.FS.ReadDir(".")
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "Cannot list bundled dashboards", "")
		return
	}
	definitions := make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		data, err := dashboards.FS.ReadFile(entry.Name())
		if err != nil || !json.Valid(data) {
			httputil.WriteError(w, http.StatusInternalServerError, "Cannot load bundled dashboard", entry.Name())
			return
		}
		definitions = append(definitions, data)
	}
	httputil.WriteData(w, definitions)
}
