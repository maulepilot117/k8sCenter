package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
	"golang.org/x/sync/errgroup"
	authz "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	clientauth "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
)

type targetInfo struct {
	ID         string        `json:"id"`
	Generation string        `json:"generation"`
	Revision   int64         `json:"revision"`
	Status     string        `json:"status"`
	Namespaces []string      `json:"namespaces"`
	Grants     []grantStatus `json:"grants"`
}
type grantStatus struct {
	Namespace string `json:"namespace"`
	Grant     string `json:"grantId"`
	Role      string `json:"role"`
	Status    string `json:"status"`
}
type managedRule struct {
	Resource    string   `json:"resource"`
	Group       string   `json:"group"`
	Verbs       []string `json:"verbs"`
	Subresource string   `json:"subresource"`
}

func pilotRules(identity access.WorkloadIdentity, ns string) []managedRule {
	if ns == "" || len(validation.IsDNS1123Label(ns)) != 0 {
		return nil
	}
	read, scale := false, false
	for _, src := range identity.Sources {
		if src.Namespace != ns {
			continue
		}
		switch src.Role {
		case "kc-editor":
			scale = true
			read = true
		case "kc-reader":
			read = true
		}
	}
	if !read {
		return nil
	}
	var out []managedRule
	for _, k := range []string{"pods", "services", "deployments", "replicasets", "statefulsets", "daemonsets"} {
		g := "apps"
		if k == "pods" || k == "services" {
			g = ""
		}
		out = append(out, managedRule{k, g, []string{"get", "list"}, ""})
		if scale && (k == "deployments" || k == "statefulsets") {
			out = append(out, managedRule{k, g, []string{"get", "update"}, "scale"})
		}
	}
	return out
}

func targetConfig(ctx context.Context, m *ManagedAccess, snap access.Snapshot, t access.Target, u access.WorkloadIdentity, at time.Time) (*rest.Config, error) {
	if len(u.Groups) == 0 || u.Username == "" {
		return nil, access.ErrUnready
	}
	desired, err := access.Desired(snap, t, at)
	if err != nil {
		return nil, err
	}
	cfg, err := m.Hub.Ready(ctx, t, desired.Digest)
	if err != nil || cfg == nil {
		return nil, access.ErrUnready
	}
	cfg = rest.CopyConfig(cfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: u.Username, Groups: u.Groups}
	cfg.Timeout = 8 * time.Second
	return cfg, nil
}

func (s *Server) managedTargets(w http.ResponseWriter, r *http.Request) {
	a := actorFor(r)
	snap, err := s.Pilot.Policy.ShadowSnapshot(r.Context())
	if err != nil {
		managedErr(w, err)
		return
	}
	if !currentMembership(w, snap, a) {
		return
	}
	type probe struct {
		target access.Target
		user   access.WorkloadIdentity
		row    targetInfo
		cfg    *rest.Config
	}
	var probes []*probe
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var workers errgroup.Group
	workers.SetLimit(4)
	for _, t := range snap.Targets {
		u, err := access.ManagedIdentity(snap, t, a.Principal, a.At)
		if err != nil {
			continue
		}
		row := targetInfo{ID: t.ID, Generation: t.Generation, Revision: t.Revision, Status: "pending"}
		for _, src := range u.Sources {
			if !slices.Contains(row.Namespaces, src.Namespace) {
				row.Namespaces = append(row.Namespaces, src.Namespace)
			}
		}
		slices.Sort(row.Namespaces)
		p := &probe{target: t, user: u, row: row}
		probes = append(probes, p)
		workers.Go(func() error {
			limit, stop := context.WithTimeout(ctx, 8*time.Second)
			defer stop()
			if limit.Err() != nil {
				return nil
			}
			cfg, err := targetConfig(limit, s.Pilot, snap, t, u, a.At)
			if err == nil {
				p.cfg = cfg
				probeGrants(limit, cfg, u, &p.row)
			}
			return nil
		})
	}
	_ = workers.Wait()
	// A slow discovery must not publish a ready row after expiry, revocation
	// or replacement. Missing observations can only produce pending rows.
	user, _ := auth.UserFromContext(r.Context())
	id, _, at, err := s.Pilot.Policy.AccessPrincipal(r.Context(), user)
	if errors.Is(err, auth.ErrSessionNotFound) {
		clusterRequestError(w, 401, "session ended")
		return
	}
	if err != nil || id != a.Principal {
		clusterRequestError(w, 503, "session verification unavailable")
		return
	}
	latest, err := s.Pilot.Policy.ShadowSnapshot(r.Context())
	if err != nil {
		managedErr(w, err)
		return
	}
	a.At = at
	if !currentMembership(w, latest, a) {
		return
	}
	targets := []targetInfo{}
	verify, stop := context.WithTimeout(r.Context(), 3*time.Second)
	defer stop()
	for _, p := range probes {
		t := p.target
		if !slices.Contains(latest.Targets, t) {
			continue
		}
		u, err := access.ManagedIdentity(latest, t, id, at)
		if err != nil || !slices.Equal(u.Groups, p.user.Groups) {
			continue
		}
		if p.cfg != nil {
			cfg, e := targetConfig(verify, s.Pilot, latest, t, u, at)
			if e != nil || cfg.Host != p.cfg.Host || cfg.BearerToken != p.cfg.BearerToken {
				p.row.Status = "pending"
				p.row.Grants = nil
			}
		}
		targets = append(targets, p.row)
	}
	writeJSON(w, 200, api.Response{Data: targets})
}

func probeGrants(ctx context.Context, cfg *rest.Config, u access.WorkloadIdentity, row *targetInfo) {
	type key struct{ ns, role string }
	checks := map[key]*string{}
	var group errgroup.Group
	// 64 editor scopes need 4 waves of 16 exact operation checks each.
	// Bound parallelism per API server and budget for remote round trips.
	group.SetLimit(16)
	for _, src := range u.Sources {
		k := key{src.Namespace, src.Role}
		if checks[k] != nil {
			continue
		}
		state := "pending"
		checks[k] = &state
		group.Go(func() error {
			rules := pilotRules(access.WorkloadIdentity{Sources: []access.Source{src}}, src.Namespace)
			if len(rules) == 0 {
				return nil
			}
			for _, rule := range rules {
				for _, verb := range rule.Verbs {
					if ctx.Err() != nil {
						return nil
					}
					ok, err := pilotReview(ctx, cfg, src.Namespace, rule, verb, "")
					if err != nil {
						return nil
					}
					if !ok {
						state = "blocked"
						return nil
					}
				}
			}
			state = "ready"
			return nil
		})
	}
	_ = group.Wait()
	row.Status = "ready"
	for _, src := range u.Sources {
		state := *checks[key{src.Namespace, src.Role}]
		if state == "pending" || state == "blocked" && row.Status == "ready" {
			row.Status = state
		}
		row.Grants = append(row.Grants, grantStatus{src.Namespace, src.GrantID, src.Role, state})
	}
}

func currentMembership(w http.ResponseWriter, snap access.Snapshot, a accessActor) bool {
	for _, p := range snap.Principals {
		if p.ID != a.Principal {
			continue
		}
		if p.Provider != "local" && (p.ExpiresAt == nil || !a.At.Before(*p.ExpiresAt)) {
			writeJSON(w, 403, api.Response{Error: &api.APIError{Code: 403, Message: "Sign in again to refresh group membership", Reason: "membership_renewal_required"}})
			return false
		}
		if p.Suspended {
			break
		}
		return true
	}
	clusterRequestError(w, 401, "session ended")
	return false
}

func pilotReview(ctx context.Context, cfg *rest.Config, ns string, rule managedRule, verb, name string) (bool, error) {
	c, err := clientauth.NewForConfig(cfg)
	if err != nil {
		return false, err
	}
	check, err := c.SelfSubjectAccessReviews().Create(ctx, &authz.SelfSubjectAccessReview{Spec: authz.SelfSubjectAccessReviewSpec{ResourceAttributes: &authz.ResourceAttributes{
		Verb: verb, Group: rule.Group, Version: "v1", Resource: rule.Resource, Subresource: rule.Subresource, Namespace: ns, Name: name,
	}}}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	if check.Status.EvaluationError != "" {
		return false, access.ErrUnready
	}
	return check.Status.Allowed && !check.Status.Denied, nil
}

type pilotRequest struct {
	cfg      *rest.Config
	identity access.WorkloadIdentity
	target   access.Target
	rules    []managedRule
}

func (s *Server) resolvePilot(w http.ResponseWriter, r *http.Request, ns string) *pilotRequest {
	id := chi.URLParam(r, "targetID")
	ids, gens := r.Header.Values("X-Cluster-ID"), r.Header.Values("X-Cluster-Generation")
	if id == "" || len(ids) != 1 || ids[0] != id || len(gens) != 1 || gens[0] == "" {
		clusterRequestError(w, 409, "select the current target generation")
		return nil
	}
	a := actorFor(r)
	snap, err := s.Pilot.Policy.ShadowSnapshot(r.Context())
	if err != nil {
		managedErr(w, err)
		return nil
	}
	if !currentMembership(w, snap, a) {
		return nil
	}
	for _, t := range snap.Targets {
		if !t.Current || t.ID != id {
			continue
		}
		u, err := access.ManagedIdentity(snap, t, a.Principal, a.At)
		if err != nil {
			break
		}
		if t.Generation != gens[0] {
			clusterRequestError(w, 409, "target replaced")
			return nil
		}
		rules := pilotRules(u, ns)
		if len(rules) == 0 {
			break
		}
		cfg, err := targetConfig(r.Context(), s.Pilot, snap, t, u, a.At)
		if err != nil {
			clusterRequestError(w, 503, "target convergence pending")
			return nil
		}
		return &pilotRequest{cfg, u, t, rules}
	}
	clusterRequestError(w, 403, "no current assignment in this namespace")
	return nil
}

// Network reviews and reads can outlive their original authorization.
// A stale result must not be sent or reused to authorize another request.
func (s *Server) stillCurrent(w http.ResponseWriter, r *http.Request, p *pilotRequest) bool {
	u, _ := auth.UserFromContext(r.Context())
	id, _, at, err := s.Pilot.Policy.AccessPrincipal(r.Context(), u)
	if err != nil || id != actorFor(r).Principal {
		if err != nil && !errors.Is(err, auth.ErrSessionNotFound) {
			managedErr(w, err)
		} else {
			clusterRequestError(w, 403, "session changed")
		}
		return false
	}
	snap, err := s.Pilot.Policy.ShadowSnapshot(r.Context())
	if err != nil {
		managedErr(w, err)
		return false
	}
	now, err := access.ManagedIdentity(snap, p.target, id, at)
	if err != nil || !slices.Contains(snap.Targets, p.target) || !slices.Equal(now.Groups, p.identity.Groups) {
		clusterRequestError(w, 409, "assignment changed")
		return false
	}
	cfg, err := targetConfig(r.Context(), s.Pilot, snap, p.target, now, at)
	if err != nil || cfg.Host != p.cfg.Host || cfg.BearerToken != p.cfg.BearerToken {
		clusterRequestError(w, 503, "target readiness changed")
		return false
	}
	return true
}

func (s *Server) managedPermissions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if len(q) != 1 || len(q["namespace"]) != 1 {
		clusterRequestError(w, 400, "select exactly one namespace")
		return
	}
	ns := q.Get("namespace")
	p := s.resolvePilot(w, r, ns)
	if p == nil {
		return
	}
	rules := []managedRule{}
	complete := true
	for _, rule := range p.rules {
		allowed := []string{}
		for _, verb := range rule.Verbs {
			ok, err := pilotReview(r.Context(), p.cfg, ns, rule, verb, "")
			if err != nil {
				complete = false
				continue
			}
			if ok {
				allowed = append(allowed, verb)
			}
		}
		if len(allowed) > 0 {
			rule.Verbs = allowed
			rules = append(rules, rule)
		}
	}
	if !s.stillCurrent(w, r, p) {
		return
	}
	writeJSON(w, 200, api.Response{Data: map[string]any{"id": p.target.ID, "generation": p.target.Generation, "revision": p.target.Revision, "namespace": ns, "rules": rules, "complete": complete, "observedAt": time.Now().UTC()}})
}

func (s *Server) managedResource(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		clusterRequestError(w, 400, "unsupported selector")
		return
	}
	ns, kind, name := chi.URLParam(r, "namespace"), chi.URLParam(r, "resource"), chi.URLParam(r, "name")
	if name != "" && len(validation.IsDNS1123Subdomain(name)) > 0 {
		clusterRequestError(w, 400, "invalid resource name")
		return
	}
	p := s.resolvePilot(w, r, ns)
	if p == nil {
		return
	}
	verb, sub := "list", ""
	if name != "" {
		verb = "get"
	}
	if r.Method == http.MethodPut {
		verb, sub = "update", "scale"
	}
	idx := slices.IndexFunc(p.rules, func(rule managedRule) bool {
		return rule.Resource == kind && rule.Subresource == sub && slices.Contains(rule.Verbs, verb)
	})
	if idx < 0 {
		clusterRequestError(w, 403, "operation outside assigned role")
		return
	}
	rule := p.rules[idx]
	var scale struct {
		Replicas        *int32 `json:"replicas"`
		ResourceVersion string `json:"resourceVersion"`
	}
	if sub != "" {
		if !decodeClusterRequest(w, r, &scale) {
			return
		}
		if name == "" || scale.Replicas == nil || *scale.Replicas < 0 || scale.ResourceVersion == "" {
			clusterRequestError(w, 400, "replicas and resourceVersion required")
			return
		}
	}
	ok, err := pilotReview(r.Context(), p.cfg, ns, rule, verb, name)
	if err != nil {
		clusterRequestError(w, 503, "Kubernetes permission check unavailable")
		return
	}
	if !ok {
		clusterRequestError(w, 403, "operation denied by target")
		return
	}
	if !s.stillCurrent(w, r, p) {
		return
	}
	c, err := dynamic.NewForConfig(p.cfg)
	if err != nil {
		clusterRequestError(w, 503, "target unavailable")
		return
	}
	client := c.Resource(schema.GroupVersionResource{Group: rule.Group, Version: "v1", Resource: kind}).Namespace(ns)
	var result any
	switch verb {
	case "list":
		result, err = client.List(r.Context(), metav1.ListOptions{})
	case "get":
		result, err = client.Get(r.Context(), name, metav1.GetOptions{})
	case "update":
		u, _ := auth.UserFromContext(r.Context())
		id := actorFor(r).Principal
		result, err = client.Update(r.Context(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "autoscaling/v1", "kind": "Scale", "metadata": map[string]any{"name": name, "namespace": ns, "resourceVersion": scale.ResourceVersion},
			"spec": map[string]any{"replicas": int64(*scale.Replicas)},
		}}, metav1.UpdateOptions{}, "scale")
		outcome := audit.ResultSuccess
		if err != nil {
			outcome = audit.ResultFailure
		}
		entry := s.newAuditEntry(r, u.Username, audit.ActionUpdate, outcome)
		entry.ClusterID = p.target.ID
		entry.ResourceKind, entry.ResourceNamespace, entry.ResourceName = kind+"/scale", ns, name
		entry.Detail = "principal=" + id + " generation=" + p.target.Generation + " username=" + p.identity.Username
		s.AuditLogger.Log(r.Context(), entry)
	}
	switch {
	case err == nil:
		if verb != "update" && !s.stillCurrent(w, r, p) {
			return
		}
		writeJSON(w, 200, api.Response{Data: result})
	case apierrors.IsNotFound(err):
		clusterRequestError(w, 404, "object unavailable")
	case apierrors.IsForbidden(err):
		clusterRequestError(w, 403, "operation denied by target")
	case apierrors.IsConflict(err):
		clusterRequestError(w, 409, "object changed, reload")
	case errors.Is(err, context.DeadlineExceeded):
		clusterRequestError(w, 504, "target timeout")
	default:
		clusterRequestError(w, 503, "operation unavailable")
	}
}
