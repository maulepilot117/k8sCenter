package ai

import "slices"

// These custom resources have no generic projection. A grant for metadata,
// events or graph discovery does not make a report readable.
var analysisKinds = map[string]string{
	"aquasecurity.github.io/v1alpha1/vulnerabilityreports": "VulnerabilityReport",
	"helm.toolkit.fluxcd.io/v2/helmreleases":               "HelmRelease",
	"velero.io/v1/backups":                                 "Backup",
}

func IsAnalysisTool(name string) bool {
	switch name {
	case "findings", "backup", "helm-summary", "change-history", "resource-requests":
		return true
	}
	return false
}

// AnalysisTarget enforces the analysis-only resource allowlist in both
// directions. Ordinary tools retain their existing kind checks.
func AnalysisTarget(tool, raw string) bool {
	_, _, _, uid, kind := NativeTarget(raw)
	if kind == "" || uid == "absent" {
		return false
	}
	switch tool {
	case "findings":
		return kind == "VulnerabilityReport"
	case "backup":
		return kind == "Backup"
	case "helm-summary":
		return kind == "HelmRelease" || kind == "Deployment"
	case "change-history":
		return slices.Contains([]string{"Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Service"}, kind)
	case "resource-requests":
		return kind == "Pod"
	}
	for _, special := range analysisKinds {
		if kind == special {
			return false
		}
	}
	return true
}

// Validate the closed summary schema again immediately before export.
// Unexpected fields, absent required counts and arbitrary strings are fatal.
func projectAnalysis(s Source, name string, in jsonObject) jsonObject {
	if !slices.Contains(s.Scope.Tools, name) || !AnalysisTarget(name, s.Target) {
		return nil
	}
	var out jsonObject
	switch name {
	case "findings":
		keys := []string{"criticalCount", "highCount", "mediumCount", "lowCount"}
		if _, present := in["unknownCount"]; present {
			keys = append(keys, "unknownCount")
		}
		out = projectCounts(in, keys...)
		if len(out) != len(keys) {
			return nil
		}
	case "backup":
		phase, _ := in["phase"].(string)
		out = projectCounts(in, "errors", "warnings")
		if len(out) != 2 || !slices.Contains([]string{
			"New", "FailedValidation", "InProgress", "WaitingForPluginOperations",
			"WaitingForPluginOperationsPartiallyFailed", "Finalizing", "FinalizingPartiallyFailed",
			"Completed", "PartiallyFailed", "Failed", "Deleting",
		}, phase) {
			return nil
		}
		out["phase"] = phase
	case "helm-summary":
		_, _, _, _, kind := NativeTarget(s.Target)
		if kind == "HelmRelease" {
			ready, _ := in["ready"].(string)
			suspended, ok := in["suspended"].(bool)
			if !ok || !slices.Contains([]string{"True", "False", "Unknown"}, ready) {
				return nil
			}
			out = jsonObject{"ready": ready, "suspended": suspended}
		} else {
			out = projectCounts(in, "desiredReplicas", "readyReplicas")
			if len(out) != 2 {
				return nil
			}
		}
	case "change-history":
		out = projectCounts(in, "applyEntries", "updateEntries", "lastChangeUnix")
		if len(out) != 3 || out["applyEntries"] == int64(0) && out["updateEntries"] == int64(0) ||
			out["lastChangeUnix"] == int64(0) || out["lastChangeUnix"].(int64) > s.ObservedAt.Unix() {
			return nil
		}
	case "resource-requests":
		out = projectCounts(in, "containers", "cpuMilli", "memoryBytes", "missingCpu", "missingMemory")
		if len(out) != 5 || in["rates"] != "unavailable" {
			return nil
		}
		n := out["containers"].(int64)
		if n < 1 || n > 256 || out["missingCpu"].(int64) > n || out["missingMemory"].(int64) > n {
			return nil
		}
		out["rates"] = "unavailable"
	default:
		return nil
	}
	out["name"] = name
	if len(out)+1 != len(in) {
		return nil
	}
	return out
}
