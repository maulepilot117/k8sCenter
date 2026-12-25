// Package remediation separates read-only simulation from a one-shot scale canary.
package remediation

import (
	"strings"
	"time"
)

// Rule binds the trial to one Deployment and monitor identity.
type Rule struct {
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	IdentityID string `json:"identityId"`
	Limits
}

type Limits struct {
	Effect                string    `json:"effect"`
	MinReplicas           int       `json:"minReplicas"`
	MaxReplicas           int       `json:"maxReplicas"`
	Delta                 int       `json:"delta"`
	CPUThreshold          int       `json:"cpuThreshold"`
	CooldownSeconds       int       `json:"cooldownSeconds"`
	MaxAttempts           int       `json:"maxAttempts"`
	HealthDeadlineSeconds int       `json:"healthDeadlineSeconds"`
	WindowStart           time.Time `json:"windowStart"`
	WindowEnd             time.Time `json:"windowEnd"`
	ExpiresAt             time.Time `json:"expiresAt"`
}

// Observation is manually recorded evidence. A nil reading is missing, never zero.
type Observation struct {
	UID              string     `json:"uid"`
	ResourceVersion  string     `json:"resourceVersion"`
	Health           string     `json:"health"`
	Controller       string     `json:"controller"`
	ObservedAt       time.Time  `json:"observedAt"`
	Replicas         *int       `json:"replicas"`
	CPUPercent       *int       `json:"cpuPercent"`
	Attempts         *int       `json:"attempts"`
	ActiveOperations *int       `json:"activeOperations"`
	LastAttemptAt    *time.Time `json:"lastAttemptAt"`
}

type Check struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
}

type Verdict struct {
	Outcome        string  `json:"outcome"`
	TargetReplicas int     `json:"targetReplicas"`
	Checks         []Check `json:"checks"`
}

type Trial struct {
	Rule        Rule        `json:"rule"`
	Observation Observation `json:"observation"`
	AsOf        time.Time   `json:"asOf"`
	Verdict     Verdict     `json:"verdict"`
}

// ValidScenario bounds operator input for recording. Missing readings and
// unsafe numeric values are replayable so Evaluate can explain the failure.
// The API separately checks asOf against its clock.
func ValidScenario(l Limits, o Observation, asOf time.Time) bool {
	if !validReplayTime(asOf) || l.Effect != "scale-up" || len(o.UID) > 128 || len(o.ResourceVersion) > 32 {
		return false
	}
	// Permit the missing value, including its UTC location. IsZero alone
	// could mask an invalid zone offset at the same instant.
	for _, t := range [...]*time.Time{&l.WindowStart, &l.WindowEnd, &l.ExpiresAt, &o.ObservedAt, o.LastAttemptAt} {
		if t != nil && *t != (time.Time{}) && !validReplayTime(*t) {
			return false
		}
	}
	for _, c := range o.UID {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
			return false
		}
	}
	for _, c := range o.ResourceVersion {
		if c < '0' || c > '9' {
			return false
		}
	}
	switch o.Health {
	case "", "healthy", "degraded", "unknown":
	default:
		return false
	}
	switch o.Controller {
	case "", "none", "hpa", "unknown":
		return true
	default:
		return false
	}
}

func validReplayTime(t time.Time) bool {
	_, offset := t.Zone()
	return !t.IsZero() && t.Year() >= 1 && t.Year() <= 9999 &&
		offset > -86400 && offset < 86400 && offset%60 == 0
}

// Evaluate replays a recorded Deployment at the supplied instant. Eligibility
// describes a hypothetical target only and grants no authority to scale.
func Evaluate(rule Rule, observation Observation, now time.Time) Verdict {
	r, o := rule, observation
	// Guard all user-controlled arithmetic, including duration conversions.
	rangeOK := r.MinReplicas >= 1 && r.MinReplicas <= r.MaxReplicas && r.MaxReplicas <= 1000
	deltaOK := r.Delta >= 1 && r.Delta <= 5
	replicasOK := rangeOK && o.Replicas != nil && *o.Replicas >= r.MinReplicas && *o.Replicas <= r.MaxReplicas
	targetOK := replicasOK && deltaOK && *o.Replicas <= r.MaxReplicas-r.Delta
	deadlineOK := r.HealthDeadlineSeconds >= 1 && r.HealthDeadlineSeconds <= 900
	fits := deadlineOK && r.WindowEnd.Sub(now) >= time.Duration(r.HealthDeadlineSeconds)*time.Second &&
		r.ExpiresAt.Sub(now) >= time.Duration(r.HealthDeadlineSeconds)*time.Second

	historyOK := o.Attempts != nil && ((*o.Attempts == 0 && o.LastAttemptAt == nil) ||
		(*o.Attempts > 0 && o.LastAttemptAt != nil && validReplayTime(*o.LastAttemptAt) && !o.LastAttemptAt.After(o.ObservedAt)))
	cooldownOK := r.CooldownSeconds >= 60 && r.CooldownSeconds <= 86400
	elapsed := cooldownOK && historyOK && (o.LastAttemptAt == nil || now.Sub(*o.LastAttemptAt) >= time.Duration(r.CooldownSeconds)*time.Second)
	cpuOK := o.CPUPercent != nil && *o.CPUPercent >= 0 && *o.CPUPercent <= 100
	thresholdOK := r.CPUThreshold >= 1 && r.CPUThreshold <= 100

	// Preserve the full ordered trace even when an early check blocks the trial.
	checks := []Check{
		{"Named Deployment", strings.TrimSpace(r.Namespace) != "" && strings.TrimSpace(r.Name) != ""},
		{"Identity bound", strings.TrimSpace(r.IdentityID) != ""},
		{"Deployment UID matches", strings.TrimSpace(r.UID) != "" && r.UID == o.UID},
		{"Resource version recorded", strings.TrimSpace(o.ResourceVersion) != ""},
		{"Scale-up only", r.Effect == "scale-up"},
		{"Replay time valid", validReplayTime(now)},
		{"Observation fresh", validReplayTime(o.ObservedAt) && !o.ObservedAt.After(now) && now.Sub(o.ObservedAt) <= time.Minute},
		{"Authorization current", validReplayTime(r.ExpiresAt) && now.Before(r.ExpiresAt)},
		{"Window open", validReplayTime(r.WindowStart) && validReplayTime(r.WindowEnd) && !now.Before(r.WindowStart) && now.Before(r.WindowEnd)},
		{"Health deadline valid", deadlineOK},
		{"Health deadline fits window and authorization", fits},
		{"No autoscaler", o.Controller == "none"},
		{"Health known", o.Health == "healthy" || o.Health == "degraded"},
		{"CPU reading valid", cpuOK},
		{"CPU threshold valid", thresholdOK},
		{"Replica range valid", rangeOK},
		{"Current replicas within range", replicasOK},
		{"Scale delta valid", deltaOK},
		{"Target within range", targetOK},
		{"No active operation", o.ActiveOperations != nil && *o.ActiveOperations == 0},
		{"Attempt history consistent", historyOK},
		{"Attempt budget available", r.MaxAttempts >= 1 && r.MaxAttempts <= 10 && o.Attempts != nil && *o.Attempts >= 0 && *o.Attempts < r.MaxAttempts},
		{"Cooldown valid", cooldownOK},
		{"Cooldown elapsed", elapsed},
	}
	degraded := o.Health == "degraded"
	highCPU := cpuOK && thresholdOK && *o.CPUPercent >= r.CPUThreshold
	verdict := Verdict{Outcome: "blocked", Checks: append(checks,
		Check{"Health degraded", degraded}, Check{"CPU threshold met", highCPU})}
	for _, check := range checks {
		if !check.Passed {
			return verdict
		}
	}
	verdict.Outcome = "no-op"
	if degraded && highCPU {
		verdict.Outcome = "eligible"
		verdict.TargetReplicas = *o.Replicas + r.Delta
	}
	return verdict
}
