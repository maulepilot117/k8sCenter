package ai

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	authorization "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

// Re-resolve the original authorization with today's session. The selection
// and grant paths both check the root UID under impersonation.
func (i *Investigations) checkGrant(ctx context.Context, u *auth.User, g sourceGrant) (contract.Decision, error) {
	q := g.Scope
	if q.AccessID != "" || q.AccessRev != 0 || q.ReadPrincipal != "" {
		if g.Grant != "" || !validModelReference(q) || q.ReadPrincipal == "" {
			return denied(), contract.ErrDispatchDenied
		}
		return i.svc.recheckHistoryRead(ctx, u, q)
	}
	d, err := i.svc.Eligible(ctx, u, q.ClusterID, g.Grant, q.AssignmentID)
	if err != nil {
		return denied(), err
	}
	s := d.Scope
	if !d.Allowed || u.ID != q.ActorID || s.Generation != q.Generation || s.BindingID != q.BindingID || s.AgentID != q.AgentID || s.AgentRev != q.AgentRev ||
		s.RouteID != q.RouteID || s.RouteRev != q.RouteRev || s.Model != q.Model || s.Profile != q.Profile || s.PolicyRev != q.PolicyRev ||
		!subset(q.Targets, s.Targets) || !subset(q.Tools, s.Tools) || !subset(q.Fields, s.Fields) || !subset(q.Namespaces, s.Namespaces) {
		return denied(), contract.ErrDispatchDenied
	}
	return d, nil
}

func (i *Investigations) authorize(ctx context.Context, h history, sid string) (*auth.User, time.Time, error) {
	if len(h.Sources) == 0 {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	first := h.Sources[0].Scope
	// Interactive model selections never hand off or import saved context.
	if first.AccessID != "" && (len(h.Sources) != 1 || h.memory != nil) {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	u, validUntil, err := i.live(ctx, first.ActorID, sid)
	if err != nil {
		return nil, time.Time{}, err
	}
	// A refresh or new login can remap an existing actor to another principal.
	if h.KubernetesUsername == "" || h.KubernetesUsername != u.KubernetesUsername {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	for _, g := range h.Sources {
		if g.Scope.InvestigationID != h.ID || g.Scope.ClusterID != first.ClusterID || g.Scope.ActorID != first.ActorID || g.Scope.AccessID != first.AccessID {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		d, err := i.checkGrant(ctx, u, g)
		if err != nil {
			return nil, time.Time{}, err
		}
		if !d.Allowed {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		// Use the current grant's expiration. A historical run's execution
		// deadline does not bound access to a retained conversation.
		if d.Scope.ExpiresAt.Before(validUntil) {
			validUntil = d.Scope.ExpiresAt
		}
	}
	// A GET on a Pod does not confer access to its logs or metrics. Never
	// reuse cached permissions, even to decide whether a result exists.
	// Bound distinct additional checks across all turns, including repeated
	// observations. This covers six built-in calls at 17 extra pins each.
	const maxContributorChecks = 128
	checked := make(map[contract.ReadPin]bool)
	for _, e := range h.Evidence {
		if !slices.ContainsFunc(h.Sources, func(g sourceGrant) bool { return contract.SameScope(g.Scope, e.Scope) }) || !slices.Contains(e.Scope.Targets, e.Target) {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		if !validReadPins(e.Scope, e.Kind, e.Target, e.ReadPins) {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		if first.AccessID != "" {
			for _, p := range e.ReadPins {
				// The root was just checked by recheckHistoryRead.
				if p.Target == first.ContextTarget || checked[p] {
					continue
				}
				if len(checked) >= maxContributorChecks || !i.checkContributor(ctx, u, first.ClusterID, p) {
					return nil, time.Time{}, contract.ErrDispatchDenied
				}
				checked[p] = true
			}
			continue
		}
		pin, ok := parseTarget(e.Target)
		if !ok {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		a := &authorization.ResourceAttributes{Namespace: pin.namespace, Name: pin.name, Verb: "get", Resource: "pods", Version: "v1"}
		switch e.Kind {
		case "logs":
			a.Subresource = "log"
		case "metrics":
			a.Group = "metrics.k8s.io"
			a.Version = "v1beta1"
		case "event":
			a.Verb = "list"
			a.Resource = "events"
			a.Name = ""
		case "object", "graph", "check":
			continue
		default:
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		if !i.allowedRead(ctx, u, first.ClusterID, a) {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
	}
	if h.memory != nil {
		if !h.Temporary || len(h.Sources) != 1 {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		m, err := i.modelMemory(ctx, u, first, *h.memory)
		if err != nil {
			return nil, time.Time{}, err
		}
		if m.ValidUntil.Before(validUntil) {
			validUntil = m.ValidUntil
		}
	}
	// The selection and root may change while Kubernetes authorizes the
	// contributors. Preserve the earlier deadline even if renewed meanwhile.
	if len(checked) > 0 {
		d, err := i.svc.recheckHistoryRead(ctx, u, first)
		if err != nil {
			return nil, time.Time{}, err
		}
		if !d.Allowed {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		if d.Scope.ExpiresAt.Before(validUntil) {
			validUntil = d.Scope.ExpiresAt
		}
	}
	fresh, end, err := i.live(ctx, first.ActorID, sid)
	if err != nil {
		return nil, time.Time{}, err
	}
	if !sameReadIdentity(fresh, u) {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	// Policy or registration can change during a subresource or directory
	// lookup. Fence the result once more before returning any content.
	p, err := i.svc.Store.Policies(ctx, first.ClusterID)
	if err != nil {
		return nil, time.Time{}, contract.ErrDispatchUnavailable
	}
	if validUntil.Before(end) {
		end = validUntil
	}
	if ctx.Err() != nil || p.ClusterID != first.ClusterID || p.BindingID != first.BindingID || p.Generation != first.Generation ||
		p.Revision != first.PolicyRev || !end.After(time.Now()) {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	return fresh, end, nil
}

func (i *Investigations) allowedRead(ctx context.Context, u *auth.User, cluster string, a *authorization.ResourceAttributes) bool {
	client, err := i.svc.Clients.ClientForCluster(ctx, cluster, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || client == nil {
		return false
	}
	result, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorization.SelfSubjectAccessReview{Spec: authorization.SelfSubjectAccessReviewSpec{ResourceAttributes: a}}, metav1.CreateOptions{})
	return err == nil && result != nil && result.Status.Allowed && !result.Status.Denied && result.Status.EvaluationError == ""
}

// Only the native collector's bounded, namespaced reads are replayable.
// Legacy grants already enumerate every target and use separate SSARs.
func validReadPins(q contract.Scope, kind, raw string, pins []contract.ReadPin) bool {
	if q.AccessID == "" {
		return q.AccessRev == 0 && q.ReadPrincipal == "" && len(pins) == 0
	}
	const maxPins = 1 + 2*8 // Root GET, plus list and GET for each of eight children.
	if q.Intent != "investigate" || raw != q.ContextTarget || len(pins) == 0 || len(pins) > maxPins || !slices.Contains(pins, contract.ReadPin{Target: raw, Verb: "get"}) {
		return false
	}
	_, ns, _, _, root := NativeTarget(raw)
	switch kind {
	case "object":
		return len(pins) == 1
	case "event-unavailable":
		// Only the root contributed to this fixed absence marker.
		return len(pins) == 1 && slices.Contains(q.Fields, "event")
	case "event":
		if len(pins) != 2 || !slices.Contains(q.Fields, "event") {
			return false
		}
	case "graph":
		if !slices.Contains(q.Fields, "graph") || root != "Deployment" && root != "Pod" {
			return false
		}
	default:
		return false
	}
	for n, p := range pins {
		if slices.Contains(pins[:n], p) {
			return false
		}
		if p.Target == raw && p.Verb == "get" {
			continue
		}
		t, ok := parseTarget(p.Target)
		if !ok || t.namespace != ns || t.uid == "absent" {
			return false
		}
		if kind == "event" {
			return p.Verb == "list" && t.gvr.Group == "" && t.gvr.Version == "v1" && t.gvr.Resource == "events"
		}
		_, _, _, _, child := NativeTarget(p.Target)
		if child != "ReplicaSet" && (root != "Deployment" || child != "Pod") {
			return false
		}
		if root == "Pod" {
			return len(pins) == 2 && p.Verb == "get"
		}
		if p.Verb != "get" && p.Verb != "list" || !slices.Contains(pins, contract.ReadPin{Target: p.Target, Verb: "get"}) || !slices.Contains(pins, contract.ReadPin{Target: p.Target, Verb: "list"}) {
			return false
		}
	}
	return kind == "graph"
}

func (i *Investigations) checkContributor(ctx context.Context, u *auth.User, cluster string, p contract.ReadPin) bool {
	t, ok := parseTarget(p.Target)
	if !ok {
		return false
	}
	if p.Verb == "list" {
		if !i.allowedRead(ctx, u, cluster, &authorization.ResourceAttributes{Namespace: t.namespace, Group: t.gvr.Group, Version: t.gvr.Version, Resource: t.gvr.Resource, Verb: "list"}) {
			return false
		}
		// Every graph list pin is paired with a separate exact GET.
		if t.gvr.Resource != "events" {
			return true
		}
	}
	dyn, err := i.svc.Clients.DynamicClientForCluster(ctx, cluster, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || dyn == nil {
		return false
	}
	r := dyn.Resource(t.gvr).Namespace(t.namespace)
	if p.Verb == "list" {
		// Events were observed via list alone. Revalidate the exact UID
		// without assuming GET permission or scanning the namespace.
		items, err := r.List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", t.name).String(), Limit: 1})
		if err != nil || items == nil || len(items.Items) != 1 {
			return false
		}
		e := items.Items[0]
		return e.GetNamespace() == t.namespace && e.GetName() == t.name && string(e.GetUID()) == t.uid
	}
	obj, err := r.Get(ctx, t.name, metav1.GetOptions{})
	return err == nil && obj != nil && obj.GetNamespace() == t.namespace && obj.GetName() == t.name && string(obj.GetUID()) == t.uid
}

func (i *Investigations) read(ctx context.Context, u *auth.User, cluster, id string) (InvestigationView, int64, error) {
	return i.readAuthorized(ctx, u, cluster, id, nil)
}

// The stream and the detail endpoint share the same ownership, membership
// and source checks. Build at most one frame under the lock. Network writes
// to the subscriber must never hold up handoff, cancellation or dispatch.
func (i *Investigations) readAuthorized(ctx context.Context, u *auth.User, cluster, id string, stream *answerRead) (InvestigationView, int64, error) {
	missing := func() (InvestigationView, int64, error) { return InvestigationView{}, 0, contract.ErrNoJob }
	if u == nil || u.Scope != "" || !validUUID(id) {
		return missing()
	}
	var h history
	var snapshot *runningSnapshot
	var rev int64
	r := i.lookup(id)
	if r != nil {
		// These bindings are immutable. A foreign subscriber must not be
		// able to distinguish a busy run from a missing one.
		if r.owner != u.ID || r.cluster != cluster || stream != nil && r.session != u.SessionID {
			return missing()
		}
		for !r.mu.TryLock() {
			if snapshot = r.running.Load(); snapshot != nil {
				break
			}
			if stream != nil {
				return InvestigationView{}, 0, contract.ErrConflict
			}
			// A dispatch may still be committing its initial state. Never
			// wait for the model response to open a thread or list history.
			select {
			case <-ctx.Done():
				return missing()
			case <-time.After(10 * time.Millisecond):
			}
		}
		if snapshot != nil {
			h, rev = snapshot.h, snapshot.rev
			if h.Temporary && (u.SessionID != r.session || !snapshot.deadline.After(time.Now())) {
				return missing()
			}
			// Empty polls must not repeat Kubernetes permission checks at
			// stream heartbeat frequency. No frame is released on this path.
			if stream != nil && stream.after == int64(len(h.Answers.Frames)) && stream.cursor == answerCursor(h, u.SessionID) {
				return InvestigationView{}, 0, contract.ErrConflict
			}
		} else {
			defer r.mu.Unlock()
			if r.run == nil || r.h.Temporary && (u.SessionID != r.session || !r.deadline.After(time.Now())) {
				return missing()
			}
			h, rev = r.h, r.rev
		}
	} else {
		t, err := i.store.LoadThread(ctx, u.ID, cluster, id)
		if err != nil || json.Unmarshal(t.Data, &h) != nil || h.Temporary {
			return missing()
		}
		rev = t.Revision
		if t.QuotaRefused {
			h.State = "quota"
		}
		switch h.State {
		case "running":
			h.State = "uncertain"
		case "queued", "collecting", "awaiting_consent", "paused":
			h.State = "expired"
		}
	}
	if h.ID != id || h.KubernetesUsername != u.KubernetesUsername || len(h.Sources) == 0 || h.Sources[0].Scope.ActorID != u.ID || h.Sources[0].Scope.ClusterID != cluster {
		return missing()
	}
	if _, _, err := i.authorize(ctx, h, u.SessionID); err != nil {
		return missing()
	}
	if snapshot == nil && h.Temporary && (r.lifetime.Err() != nil || !r.deadline.After(time.Now())) {
		return missing()
	}
	if stream != nil {
		if snapshot != nil {
			if r.lifetime.Err() != nil || !snapshot.deadline.After(time.Now()) {
				return missing()
			}
			if r.running.Load() != snapshot {
				return InvestigationView{}, 0, contract.ErrConflict
			}
			return InvestigationView{}, 0, stream.frameAfter(h, u.SessionID, true, false)
		}
		return InvestigationView{}, 0, stream.next(h, u.SessionID, r)
	}
	q := h.Sources[len(h.Sources)-1].Scope
	v := InvestigationView{TimingV2: h.TimingV2, ID: id, JobID: h.JobID, State: h.State, Temporary: h.Temporary, AgentID: q.AgentID, AgentRev: q.AgentRev, Messages: slices.Clone(h.Messages)}
	if snapshot != nil {
		if r.lifetime.Err() != nil || r.running.Load() != snapshot || !snapshot.deadline.After(time.Now()) {
			// The snapshot changed during authorization. Read the settled
			// result through the normal, newly authorized detail path.
			if ctx.Err() != nil || r.lifetime.Err() != nil || !snapshot.deadline.After(time.Now()) {
				return missing()
			}
			return i.readAuthorized(ctx, u, cluster, id, nil)
		}
		if r.session == u.SessionID {
			v.ActiveDeadline = snapshot.activeDeadline
		}
		r = nil // Never inspect mutable run fields outside its lock.
	}
	v.Intent, v.Target = q.Intent, q.ContextTarget
	v.Scope = &InvestigationScope{
		Simple:    q.AccessID != "",
		ClusterID: q.ClusterID, Generation: q.Generation, RouteID: q.RouteID, RouteRev: q.RouteRev,
		Model: q.Model, Profile: q.Profile, Namespaces: slices.Clone(q.Namespaces), Targets: slices.Clone(q.Targets),
		Tools: append([]string{}, q.Tools...), Fields: slices.Clone(q.Fields),
		Since: q.Since, Until: q.Until, ExpiresAt: q.ExpiresAt, MaxBytes: q.MaxBytes,
	}
	if !q.LogUntil.IsZero() {
		v.Scope.Until = q.LogUntil
	}
	// Older snapshots have no recorded level or narrowed execution deadline.
	v.Level = h.Level
	if !h.Deadline.IsZero() && h.Deadline.Before(q.ExpiresAt) {
		v.Scope.ExpiresAt = h.Deadline
	}
	// A retained snapshot cannot resume. Change rechecks authorization and
	// accepts only a resume request when the active run is paused.
	active := r != nil && r.session == u.SessionID && r.available(time.Now()) && r.lifetime.Err() == nil
	if h.State == "paused" && h.Reason == selectionUnavailable || h.Reason == "active_timeout" {
		v.Reason = h.Reason
	}
	if h.outputDenied() {
		v.Reason = h.Reason
		if h.Reason == "output_limit" {
			v.OutputTokenLimit = h.OutputTokenLimit
		}
	}
	v.CanFollowUp = new(active && r.parked && (h.State == "complete" || h.State == "paused" && v.Reason != selectionUnavailable))
	// Match the stream's lease boundary. An approved run (including a
	// follow-up with reusable consent) stays awaiting_consent until Dispatch.
	// Next parks it for review only if it still needs a decision.
	if r != nil && !r.parked && (v.State == "complete" || v.State == "paused" || v.State == "awaiting_consent") {
		v.State = "running"
	}
	v.ContextOmitted = h.ContextOmitted
	// This is a UI hint, never a change capability. Only the original
	// Deployment can become the target, even with a larger dependency graph.
	if v.State == "complete" && !v.Temporary && q.SessionID == u.SessionID && rev > 0 &&
		(q.Intent == "investigate" || q.AccessID == "" && q.Intent == "review-change") &&
		q.ExpiresAt.After(time.Now()) && slices.Contains(q.Targets, q.ContextTarget) &&
		(q.AccessID != "" || q.AgentID == "deployment" && h.Level >= 2) {
		_, _, _, uid, kind := NativeTarget(q.ContextTarget)
		if q.AccessID == "" && (kind == "Deployment" || kind == "Service") {
			v.WorkloadGrantID = h.Sources[len(h.Sources)-1].Grant
			v.WorkloadAssignmentID = q.AssignmentID
		}
		if kind == "Deployment" && uid != "absent" {
			v.ScalePreview = rev
			v.scaleSource = h.Sources[len(h.Sources)-1]
		}
	}
	h.showDiagnostic(&v)
	for _, e := range h.Evidence {
		v.Evidence = append(v.Evidence, Observation{ID: e.ID, Kind: e.Kind, Target: e.Target, ObservedAt: e.ObservedAt, Text: string(e.Sanitized), Incomplete: e.Incomplete, Truncated: e.Truncated})
	}
	if active {
		r.timing(&v)
	}
	if active && v.State == "awaiting_consent" {
		preview := r.preview.Request
		preview.Scope = contract.Scope{}
		v.Preview = &preview
		v.Digest = hex.EncodeToString(r.digest[:])
		v.Strict = r.strict
	}
	return v, rev, nil
}

func (i *Investigations) Detail(ctx context.Context, u *auth.User, cluster, id string) (InvestigationView, error) {
	v, _, err := i.read(ctx, u, cluster, id)
	return v, err
}

func (i *Investigations) History(ctx context.Context, u *auth.User, cluster, search string) ([]InvestigationView, error) {
	if u == nil || u.Scope != "" || len(search) > 256 {
		return nil, contract.ErrDispatchDenied
	}
	if _, _, err := i.live(ctx, u.ID, u.SessionID); err != nil {
		return nil, err
	}
	ids, err := i.store.ListThreadIDs(ctx, u.ID, cluster)
	if err != nil {
		return nil, err
	}
	out := []InvestigationView{}
	for _, id := range ids {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		v, err := i.Detail(ctx, u, cluster, id)
		if err != nil {
			continue
		}
		if search != "" && !slices.ContainsFunc(v.Messages, func(m contract.Message) bool {
			return strings.Contains(strings.ToLower(m.Content), strings.ToLower(search))
		}) {
			continue
		}
		out = append(out, InvestigationView{ID: id, State: v.State, AgentID: v.AgentID, AgentRev: v.AgentRev})
	}
	return out, nil
}

func (i *Investigations) Delete(ctx context.Context, u *auth.User, cluster, id string) error {
	v, rev, err := i.read(ctx, u, cluster, id)
	if err != nil {
		return err
	}
	if r := i.lookup(id); r != nil {
		if r.session != u.SessionID {
			return contract.ErrNoJob
		}
		if err = i.Stop(ctx, u, cluster, id, uuid.NewString()); err != nil {
			return err
		}
		if v.Temporary {
			return nil
		}
		_, rev, err = i.read(ctx, u, cluster, id)
		if err != nil {
			return err
		}
	}
	if err := i.store.DeleteThread(ctx, u.ID, cluster, id, rev); err != nil {
		return err
	}
	i.invalidateMemory(ctx, id)
	return nil
}
