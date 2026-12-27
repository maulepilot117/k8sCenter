// Package native collects bounded read-only evidence on the backend.
// A target is a policy pin, never a query, path, selector or client choice.
package native

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type configRouter interface {
	RESTConfigForCluster(context.Context, string, string, []string) (*rest.Config, error)
	TargetSchemaFor(context.Context, string, string, []string) (*k8s.TargetSchema, error)
}

type Collector struct {
	Clients   configRouter
	Authorize func(context.Context, contract.Scope, ai.ToolRef) (*auth.User, contract.Decision, error)
}

type pin struct {
	gvr                        schema.GroupVersionResource
	namespace, name, uid, kind string
}

func parsePin(raw string) (pin, bool) {
	gvr, ns, name, uid, kind := ai.NativeTarget(raw)
	return pin{gvr, ns, name, uid, kind}, kind != ""
}

func (p pin) matches(obj *unstructured.Unstructured) bool {
	return obj != nil && obj.GetAPIVersion() == p.gvr.GroupVersion().String() && obj.GetKind() == p.kind &&
		obj.GetName() == p.name && obj.GetNamespace() == p.namespace && string(obj.GetUID()) == p.uid
}

func (p pin) readPinned(ctx context.Context, dyn dynamic.Interface) (*unstructured.Unstructured, error) {
	obj, err := dyn.Resource(p.gvr).Namespace(p.namespace).Get(ctx, p.name, metav1.GetOptions{})
	if err != nil || !p.matches(obj) {
		return nil, contract.ErrDispatchDenied
	}
	return obj, nil
}

// Tools attaches only implemented read tools. A diff needs two separately
// authorized snapshots and stays unbound until change analysis.
func (c *Collector) Tools() []ai.Tool {
	tools := ai.NativeTools()
	for i, t := range tools {
		if t.ID == "events" && t.Version != 2 {
			continue
		}
		switch t.ID {
		case "deployment-status", "metadata", "events", "rollout", "checks", "dependency-graph", "metrics", "logs", "connectivity", "network-policy", "volume",
			"findings", "helm-summary", "backup", "change-history", "resource-requests":
			tools[i].Collect = func(ctx context.Context, s contract.Scope, target string) (ai.Source, error) {
				src, _, err := c.source(ctx, s, t, target)
				return src, err
			}
		}
	}
	return tools
}

// Collect is for trusted orchestration. Agent tool calls enter through
// AgentRun.Call, which additionally charges the shared run budget.
func (c *Collector) Collect(ctx context.Context, s contract.Scope, toolID string, args json.RawMessage) ([]contract.Evidence, error) {
	target, err := ai.NativeArgs(args)
	if err != nil {
		return nil, err
	}
	for _, t := range c.Tools() {
		if t.ID != toolID || t.Collect == nil || !collectionAllowed(s, t) {
			continue
		}
		src, d, err := c.source(ctx, s, t, target)
		if err != nil {
			return nil, err
		}
		e, err := ai.ProjectTool(d, t, src, t.MaxBytes)
		if err != nil {
			return nil, err
		}
		return []contract.Evidence{e}, nil
	}
	return nil, contract.ErrDispatchDenied
}

func (c *Collector) authorize(ctx context.Context, s contract.Scope, ref ai.ToolRef) (*auth.User, contract.Decision, error) {
	deny := contract.ErrDispatchDenied
	if ctx.Err() != nil {
		return nil, contract.Decision{}, ctx.Err()
	}
	if c == nil || c.Clients == nil || c.Authorize == nil || s.ActorID == "" || s.SessionID == "" || s.ClusterID == "" || s.Generation == "" || s.BindingID == "" || !s.ExpiresAt.After(time.Now()) {
		return nil, contract.Decision{}, deny
	}
	u, d, err := c.Authorize(ctx, s, ref)
	if err != nil || u == nil || u.Scope != "" || u.ID != s.ActorID || u.SessionID != s.SessionID || u.KubernetesUsername == "" || !d.Allowed || d.Level < 1 || d.Level > 3 || !contract.SameScope(s, d.Scope) {
		return nil, contract.Decision{}, deny
	}
	schema, err := c.Clients.TargetSchemaFor(ctx, s.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || schema == nil || schema.ClusterID != s.ClusterID || schema.Generation != s.Generation {
		return nil, contract.Decision{}, deny
	}
	d.Scope = s
	return u, d, nil
}

// Existing grants pin graph v1. Only interactive investigations may
// discover children, and never through the legacy logs or analysis tools.
func collectionAllowed(s contract.Scope, t ai.Tool) bool {
	if s.AccessID == "" {
		return s.AccessRev == 0 && (t.ID != "dependency-graph" || t.Version == 1)
	}
	if s.AccessRev <= 0 || s.Intent != "investigate" || len(s.Targets) != 1 || s.ContextTarget != s.Targets[0] || len(s.Namespaces) != 1 {
		return false
	}
	switch t.ID {
	case "deployment-status", "metadata":
		return t.Version == 1
	case "events", "dependency-graph":
		return t.Version == 2
	}
	return false
}

func (c *Collector) source(ctx context.Context, s contract.Scope, t ai.Tool, raw string) (ai.Source, contract.Decision, error) {
	deny := func(err error) (ai.Source, contract.Decision, error) { return ai.Source{}, contract.Decision{}, err }
	p, ok := parsePin(raw)
	if !ok || !collectionAllowed(s, t) || !ai.NativeToolTarget(s, t, raw) {
		return deny(contract.ErrDispatchDenied)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.MaxSeconds)*time.Second)
	defer cancel()
	ref := ai.ToolRef{ID: t.ID, Version: t.Version}
	u, _, err := c.authorize(ctx, s, ref)
	if err != nil {
		return deny(err)
	}
	user, groups := u.KubernetesUsername, slices.Clone(u.KubernetesGroups)
	cfg, err := c.Clients.RESTConfigForCluster(ctx, s.ClusterID, user, groups)
	if err != nil || cfg == nil {
		return deny(contract.ErrDispatchUnavailable)
	}
	if s.AccessID != "" && (s.ReadPrincipal != user || cfg.Impersonate.UserName != user || !slices.Equal(cfg.Impersonate.Groups, groups) || cfg.Impersonate.UID != "" || len(cfg.Impersonate.Extra) != 0) {
		return deny(contract.ErrDispatchDenied)
	}
	httpClient, err := collectionClient(cfg)
	if err != nil {
		return deny(contract.ErrDispatchUnavailable)
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, httpClient)
	if err != nil || dyn == nil {
		return deny(contract.ErrDispatchUnavailable)
	}
	root, err := p.readPinned(ctx, dyn)
	if err != nil {
		return deny(err)
	}
	src := ai.Source{Scope: s, Target: raw, Verb: "get", Kind: t.Kind, ObservedAt: time.Now().UTC(), Complete: true}
	if s.AccessID != "" {
		src.ReadPins = []contract.ReadPin{{Target: raw, Verb: "get"}}
	}
	switch t.ID {
	case "deployment-status", "metadata":
		src, err = statusSource(root, src, t.Field)
	case "rollout":
		src, err = rolloutSource(root, src)
	case "connectivity", "network-policy", "volume":
		src, err = infrastructureSource(root, src)
	case "findings", "helm-summary", "backup", "change-history", "resource-requests":
		src, err = analysisSource(root, src, t.ID)
	case "events":
		src, err = eventSource(ctx, dyn, root, src)
	case "checks", "dependency-graph":
		src, err = graphSource(ctx, dyn, root, src)
	case "logs", "metrics":
		if t.ID == "logs" {
			client, e := kubernetes.NewForConfigAndClient(cfg, httpClient)
			if e != nil || client == nil {
				return deny(contract.ErrDispatchUnavailable)
			}
			src, err = logSource(ctx, client, root, src)
		} else {
			src, err = metricSource(ctx, dyn, root, src)
		}
	default:
		return deny(contract.ErrDispatchDenied)
	}
	if ctx.Err() != nil {
		return deny(ctx.Err())
	}
	if err != nil {
		return deny(contract.ErrDispatchUnavailable)
	}
	// Name-addressed subresources and related reads must still belong to the
	// same object when the request completes.
	if t.Kind != "object" {
		if _, err = p.readPinned(ctx, dyn); err != nil {
			return deny(err)
		}
	}
	fresh, d, err := c.authorize(ctx, s, ref)
	if err != nil {
		return deny(err)
	}
	if fresh.KubernetesUsername != user || !slices.Equal(fresh.KubernetesGroups, groups) || ctx.Err() != nil {
		return deny(contract.ErrDispatchDenied)
	}
	return src, d, nil
}

func statusSource(root *unstructured.Unstructured, src ai.Source, field string) (ai.Source, error) {
	obj := map[string]any{"apiVersion": root.GetAPIVersion(), "kind": root.GetKind(), "metadata": map[string]any{"name": root.GetName(), "namespace": root.GetNamespace(), "uid": root.GetUID()}}
	if status, present := root.Object["status"]; field == "status" && present {
		if src.Scope.AccessID != "" {
			counts := map[string]any{}
			for _, key := range []string{"replicas", "availableReplicas", "unavailableReplicas", "readyReplicas", "updatedReplicas"} {
				n, present, err := unstructured.NestedInt64(root.Object, "status", key)
				if err != nil || n < 0 {
					return ai.Source{}, contract.ErrDispatchUnavailable
				}
				if present {
					counts[key] = n
				}
			}
			obj["status"] = counts
		} else {
			obj["status"] = status
		}
	}
	raw, err := json.Marshal(obj)
	src.Raw = raw
	return src, err
}
