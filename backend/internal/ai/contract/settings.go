package contract

import "time"

// ModelSnapshot preserves unknown capability values from operator reports.
type ModelSnapshot struct {
	RouteID          string    `json:"routeId"`
	RouteRev         int64     `json:"routeRev"`
	Model            string    `json:"model"`
	ObservedAt       time.Time `json:"observedAt"`
	Streaming        *bool     `json:"streaming"`
	Tools            *bool     `json:"tools"`
	StructuredOutput *bool     `json:"structuredOutput"`
	UsageSupport     *bool     `json:"usageSupport"`
	ContextLimit     *int64    `json:"contextLimit"`
	PlanningLimit    int64     `json:"-"` // Ephemeral restriction from incomplete provider metadata.
}
