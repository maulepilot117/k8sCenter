package ai

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

type jsonObject = map[string]any

// Validate the entire document before building a tree. jsontext checks UTF-8,
// surrogate pairs and duplicate decoded names. Also reject case collisions,
// excessive breadth/depth and trailing values, even in fields we will discard.
func decodeStructured(raw []byte) jsonObject {
	const maxDepth = 32
	var names [maxDepth + 1]map[string]bool
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	for tokens := 0; tokens < 32768; tokens++ {
		tok, err := d.ReadToken()
		depth := d.StackDepth()
		if err == io.EOF {
			_, count := d.StackIndex(0)
			if count != 1 {
				return nil
			}
			var root jsonObject
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if dec.Decode(&root) != nil {
				return nil
			}
			return root
		}
		if err != nil || depth > maxDepth {
			return nil
		}
		switch tok.Kind() {
		case jsontext.KindBeginObject:
			names[depth] = make(map[string]bool)
		case jsontext.KindString:
			if kind, n := d.StackIndex(depth); kind == jsontext.KindBeginObject && n%2 == 1 {
				key := strings.ToLower(tok.String())
				if names[depth][key] {
					return nil
				}
				names[depth][key] = true
			}
		}
	}
	return nil
}

const unavailableDeploymentStatus = `{"status":"unavailable"}`

func projectStructured(s Source) ([]byte, error) {
	t, ok := parseTarget(s.Target)
	if !ok || !knownProfile(s.Scope.Profile) {
		return nil, errProjection
	}
	in := decodeStructured(s.Raw)
	if in == nil || s.Kind != "object" && !slices.Contains(s.Scope.Fields, s.Kind) {
		return nil, errProjection
	}
	var out jsonObject
	switch s.Kind {
	case "object":
		out = projectKubeObject(s, t, in)
		// A non-nil empty projection passed the exact identity and counter
		// checks. Kubernetes may omit every zero-valued Deployment counter.
		if out != nil && len(out) == 0 && s.Scope.ContextTarget == s.Target &&
			t.gvr.Group == "apps" && t.gvr.Resource == "deployments" && slices.Equal(s.Scope.Fields, []string{"status"}) {
			return []byte(unavailableDeploymentStatus), nil
		}
	case "diff":
		if s.Scope.Profile == "restricted" || len(in) != 2 {
			return nil, errProjection
		}
		out = jsonObject{}
		for _, side := range []string{"before", "after"} {
			obj, _ := in[side].(jsonObject)
			projected := projectKubeObject(s, t, obj)
			if len(projected) == 0 {
				return nil, errProjection
			}
			out[side] = projected
		}
	case "event", "check", "metrics", "graph":
		out = projectSummary(s, in)
	}
	if len(out) == 0 {
		return nil, errProjection
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, errProjection
	}
	return b, nil
}

var summaryIdentifier = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,62}$`)

// Summary DTOs come from trusted collectors, never raw Events or topology
// records. Only this target's counters, enums and identifiers are accepted.
func projectSummary(s Source, in jsonObject) jsonObject {
	if in["target"] != s.Target {
		return nil
	}
	var out jsonObject
	switch s.Kind {
	case "metrics", "graph":
		keys := []string{"cpuMilli", "memoryBytes"}
		if s.Kind == "graph" {
			keys = []string{"nodeCount", "edgeCount"}
		}
		out = projectCounts(in, keys...)
		if len(out) != 2 {
			return nil
		}
		if s.Kind == "graph" && s.Scope.AccessID != "" {
			// Each counted node must have its own replayable GET, including
			// the root. List permissions are checked separately on replay.
			var nodes int64
			for _, p := range s.ReadPins {
				if p.Verb == "get" {
					nodes++
				}
			}
			if out["nodeCount"] != nodes || out["edgeCount"] != nodes-1 {
				return nil
			}
		}
	case "event":
		reason, _ := in["reason"].(string)
		if in["type"] != "Normal" && in["type"] != "Warning" || !summaryIdentifier.MatchString(reason) || !safeText([]byte(reason)) {
			return nil
		}
		out = projectCounts(in, "count")
		if len(out) != 1 {
			return nil
		}
		out["type"], out["reason"] = in["type"], reason
	case "check":
		name, _ := in["name"].(string)
		if IsAnalysisTool(name) {
			return projectAnalysis(s, name, in)
		}
		switch name {
		case "connectivity", "network-policy", "volume":
			return projectInfrastructure(s, name, in)
		}
		status, _ := in["status"].(string)
		if !summaryIdentifier.MatchString(name) || !safeText([]byte(name)) ||
			!slices.Contains([]string{"pass", "fail", "unknown"}, status) {
			return nil
		}
		out = jsonObject{"name": name, "status": status}
	}
	if len(out)+1 != len(in) {
		return nil
	}
	return out
}

// No free-form strings from the API are valid in an infrastructure check.
// Verify the tool grant and resource again at the projection boundary.
func projectInfrastructure(s Source, name string, in jsonObject) jsonObject {
	_, _, _, uid, kind := NativeTarget(s.Target)
	if uid == "absent" || InfrastructureTool(kind) != name || !slices.Contains(s.Scope.Tools, name) {
		return nil
	}
	var out jsonObject
	switch kind {
	case "Service":
		t, _ := in["type"].(string)
		out = projectCounts(in, "ports", "selectorKeys", "ingressPoints")
		if len(out) != 3 || !slices.Contains([]string{"ClusterIP", "NodePort", "LoadBalancer", "ExternalName"}, t) {
			return nil
		}
		out["type"] = t
	case "EndpointSlice":
		out = projectCounts(in, "endpoints", "ready", "unknown")
		if len(out) != 3 || out["endpoints"].(int64) > 1000 || out["ready"].(int64) > out["endpoints"].(int64)-out["unknown"].(int64) {
			return nil
		}
	case "NetworkPolicy":
		out = projectCounts(in, "ingressRules", "egressRules")
		ingress, iok := in["ingress"].(bool)
		egress, eok := in["egress"].(bool)
		if len(out) != 2 || !iok || !eok || !ingress && !egress ||
			!ingress && out["ingressRules"] != int64(0) || !egress && out["egressRules"] != int64(0) {
			return nil
		}
		out["ingress"], out["egress"] = ingress, egress
	case "PersistentVolumeClaim":
		phase, _ := in["phase"].(string)
		out = projectCounts(in, "requestedBytes", "capacityBytes")
		requested, _ := out["requestedBytes"].(int64)
		capacity, present := out["capacityBytes"].(int64)
		if requested == 0 || present && capacity == 0 || phase == "Bound" && !present ||
			!slices.Contains([]string{"Bound", "Lost", "Pending"}, phase) {
			return nil
		}
		out["phase"] = phase
	default:
		return nil
	}
	out["name"] = name
	if len(out)+1 != len(in) {
		return nil
	}
	return out
}

var projectedKinds = map[string]string{
	"v1/persistentvolumeclaims":            "PersistentVolumeClaim",
	"networking.k8s.io/v1/networkpolicies": "NetworkPolicy",
	"discovery.k8s.io/v1/endpointslices":   "EndpointSlice",
	"v1/pods":                              "Pod", "v1/services": "Service", "v1/configmaps": "ConfigMap",
	"apps/v1/deployments": "Deployment", "apps/v1/replicasets": "ReplicaSet",
	"apps/v1/statefulsets": "StatefulSet", "apps/v1/daemonsets": "DaemonSet",
	"batch/v1/jobs": "Job", "batch/v1/cronjobs": "CronJob",
}

func projectKubeObject(s Source, t target, obj jsonObject) jsonObject {
	version := t.gvr.GroupVersion().String()
	kind := projectedKinds[version+"/"+t.gvr.Resource]
	meta, _ := obj["metadata"].(jsonObject)
	if kind == "" || obj["apiVersion"] != version || obj["kind"] != kind ||
		meta["name"] != t.name || meta["namespace"] != t.namespace || meta["uid"] != t.uid {
		return nil
	}
	fields := s.Scope.Fields
	out := jsonObject{}
	if slices.Contains(fields, "metadata") {
		if !safeText([]byte(t.name)) || !safeText([]byte(t.namespace)) || !safeText([]byte(t.uid)) {
			return nil
		}
		out["apiVersion"], out["kind"] = version, kind
		out["metadata"] = jsonObject{"name": t.name, "namespace": t.namespace, "uid": t.uid}
	}
	if slices.Contains(fields, "status") {
		if raw, present := obj["status"]; present {
			status, ok := raw.(jsonObject)
			if !ok {
				return nil
			}
			health := projectStatus(kind, status)
			if health == nil {
				return nil
			}
			if len(health) > 0 {
				out["status"] = health
			}
		}
	}
	if kind == "ConfigMap" && s.Scope.Profile == "extended" {
		data := projectConfigData(fields, obj)
		if data == nil {
			return nil
		}
		if len(data) > 0 {
			out["data"] = data
		}
	}
	if kind != "ConfigMap" && kind != "Service" && s.Scope.Profile != "restricted" && slices.Contains(fields, "workload") {
		spec, _ := obj["spec"].(jsonObject)
		projected := projectWorkload(kind, spec)
		if len(projected) == 0 {
			return nil
		}
		out["spec"] = projected
	}
	return out
}

func projectConfigData(fields []string, obj jsonObject) jsonObject {
	out := jsonObject{}
	data, _ := obj["data"].(jsonObject)
	var ordered []string
	for _, field := range fields {
		key, ok := strings.CutPrefix(field, "configMap.data.")
		if !ok {
			continue
		}
		if _, duplicate := out[key]; duplicate {
			continue
		}
		value, ok := data[key].(string)
		if !ok || len(out) >= 32 || len(validation.IsConfigMapKey(key)) != 0 || !safeFieldName(key) || !safeText([]byte(value)) {
			return nil
		}
		out[key] = value
		ordered = append(ordered, key)
	}
	// Look for a credential spanning multiple grants, both in requested
	// order and in the sorted key order emitted by encoding/json.
	if len(out) > 1 {
		for _, keys := range [][]string{ordered, slices.Sorted(maps.Keys(out))} {
			var joined strings.Builder
			for _, key := range keys {
				joined.WriteString(out[key].(string))
			}
			if !safeText([]byte(joined.String())) {
				return nil
			}
		}
	}
	return out
}

func projectCounts(in jsonObject, keys ...string) jsonObject {
	out := jsonObject{}
	for _, key := range keys {
		if raw, present := in[key]; present {
			n, _ := raw.(json.Number)
			count, err := n.Int64()
			if err != nil || count < 0 {
				return nil
			}
			out[key] = count
		}
	}
	return out
}

func projectStatus(kind string, status jsonObject) jsonObject {
	switch kind {
	case "Deployment":
		return projectCounts(status, "replicas", "availableReplicas", "unavailableReplicas", "readyReplicas", "updatedReplicas")
	case "StatefulSet":
		return projectCounts(status, "replicas", "availableReplicas", "currentReplicas", "readyReplicas", "updatedReplicas")
	case "ReplicaSet":
		return projectCounts(status, "replicas", "availableReplicas", "readyReplicas")
	case "DaemonSet":
		return projectCounts(status, "numberReady", "desiredNumberScheduled", "numberUnavailable")
	case "Job":
		return projectCounts(status, "active", "succeeded", "failed")
	case "Pod":
		raw, ok := status["phase"]
		if !ok {
			return jsonObject{}
		}
		phase, _ := raw.(string)
		if !slices.Contains([]string{"Pending", "Running", "Succeeded", "Failed", "Unknown"}, phase) {
			return nil
		}
		return jsonObject{"phase": phase}
	}
	return jsonObject{}
}

func projectWorkload(kind string, spec jsonObject) jsonObject {
	if kind == "CronJob" {
		template, _ := spec["jobTemplate"].(jsonObject)
		job, _ := template["spec"].(jsonObject)
		projected := projectWorkload("Job", job)
		if len(projected) == 0 {
			return nil
		}
		return jsonObject{"jobTemplate": jsonObject{"spec": projected}}
	}
	if kind == "Pod" {
		return projectContainers(spec)
	}
	out := jsonObject{}
	switch kind {
	case "Deployment", "ReplicaSet", "StatefulSet":
		out = projectCounts(spec, "replicas")
	case "Job":
		out = projectCounts(spec, "parallelism", "completions")
	}
	if out == nil {
		return nil
	}
	if raw, present := spec["template"]; present {
		template, _ := raw.(jsonObject)
		pod, _ := template["spec"].(jsonObject)
		containers := projectContainers(pod)
		if containers == nil {
			return nil
		}
		out["template"] = jsonObject{"spec": containers}
	}
	return out
}

// Support a narrow set of decimal CPU and memory quantities. No arbitrary
// strings, extended resource names, commands, images, volumes or env values.
var projectedQuantity = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,6})?([numkMGTPE]|[KMGTPE]i)?$`)

func projectContainers(pod jsonObject) jsonObject {
	containers, _ := pod["containers"].([]any)
	if len(containers) == 0 || len(containers) > 128 {
		return nil
	}
	out := make([]jsonObject, 0, len(containers))
	for _, raw := range containers {
		container, _ := raw.(jsonObject)
		name, _ := container["name"].(string)
		if len(validation.IsDNS1123Label(name)) != 0 || !safeText([]byte(name)) {
			return nil
		}
		projected := jsonObject{"name": name}
		resources, ok := container["resources"].(jsonObject)
		if !ok && container["resources"] != nil {
			return nil
		}
		limits := jsonObject{}
		for _, class := range []string{"requests", "limits"} {
			values, ok := resources[class].(jsonObject)
			if !ok && resources[class] != nil {
				return nil
			}
			amounts := jsonObject{}
			for _, key := range []string{"cpu", "memory"} {
				if raw, present := values[key]; present {
					amount, _ := raw.(string)
					if !projectedQuantity.MatchString(amount) {
						return nil
					}
					amounts[key] = amount
				}
			}
			if len(amounts) > 0 {
				limits[class] = amounts
			}
		}
		if len(limits) > 0 {
			projected["resources"] = limits
		}
		out = append(out, projected)
	}
	return jsonObject{"containers": out}
}
