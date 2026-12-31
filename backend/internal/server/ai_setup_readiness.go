package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	authz "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A point-in-time check for the signed-in administrator only. No credentials,
// log contents, other principals' grants or session identifiers are returned.
func (s *Server) handleAISetupReadiness(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GrantID      string `json:"grantId"`
		AssignmentID string `json:"assignmentId"`
		BindingID    string `json:"bindingId"`
		Generation   string `json:"generation"`
		PolicyRev    int64  `json:"policyRev"`
		RouteID      string `json:"routeId"`
		RouteRev     int64  `json:"routeRev"`
		Model        string `json:"model"`
	}
	s.aiAudited(w, r, "eligibility.check", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if !auth.IsAdmin(u) || !validConnectionID(req.GrantID) || r.URL.RawQuery != "" {
			return nil, errAIInvalid
		}
		reader, ok := s.AI.Store.(interface {
			SetupCapacity(context.Context, contract.Scope) (contract.SetupCapacity, error)
		})
		if !ok || s.AI.Agents == nil || s.AI.Router == nil || s.AI.Clients == nil {
			return nil, contract.ErrDispatchUnavailable
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		u, sessionEnd, err := (modelSetup{s.AI, s.AI.Router}).admin(ctx, u)
		if err != nil {
			return nil, err
		}
		d, err := s.AI.Eligible(ctx, u, e.ClusterID, req.GrantID, req.AssignmentID)
		if err != nil {
			return nil, err
		}
		if !d.Allowed {
			return nil, contract.ErrDispatchDenied
		}
		q := d.Scope
		if q.BindingID != req.BindingID || q.PolicyRev != req.PolicyRev || q.Generation != req.Generation || q.RouteID != req.RouteID || q.RouteRev != req.RouteRev || q.Model != req.Model {
			return nil, contract.ErrConflict
		}
		agent, err := s.AI.Agents.Pinned(ctx, q.AgentID, q.AgentRev)
		if err != nil {
			return nil, err
		}
		cap, err := reader.SetupCapacity(ctx, q)
		if err != nil {
			return nil, err
		}
		var model *contract.ModelSnapshot
		if svc := s.AI.Investigations; svc != nil && svc.Model != nil {
			m, err := svc.Model(ctx, q.RouteID, q.RouteRev, q.Model)
			if err != nil && !errors.Is(err, contract.ErrConnectionNotFound) {
				return nil, err
			}
			if err == nil && m.RouteID == q.RouteID && m.RouteRev == q.RouteRev && m.Model == q.Model {
				model = &m
			}
		}
		allowedLogs := []string{}
		if slices.Contains(q.Tools, "logs") && slices.Contains(q.Fields, "logs") && q.Profile != "restricted" {
			client, err := s.AI.Clients.ClientForCluster(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
			if err != nil || client == nil {
				return nil, contract.ErrDispatchUnavailable
			}
			eligible := make([]bool, len(q.Targets))
			err = auth.RunPermissionChecks(ctx, len(q.Targets), func(ctx context.Context, i int) error {
				pin := q.Targets[i]
				_, ns, name, uid, kind := ai.NativeTarget(pin)
				if kind != "Pod" {
					return nil
				}
				review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authz.SelfSubjectAccessReview{
					Spec: authz.SelfSubjectAccessReviewSpec{ResourceAttributes: &authz.ResourceAttributes{Namespace: ns, Name: name, Resource: "pods", Subresource: "log", Verb: "get", Version: "v1"}},
				}, metav1.CreateOptions{})
				if err != nil || review == nil || !review.Status.Allowed || review.Status.Denied || review.Status.EvaluationError != "" {
					return nil
				}
				pod, err := client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
				if err == nil && pod != nil && string(pod.UID) == uid && len(pod.Spec.Containers) == 1 {
					eligible[i] = true
				}
				return nil
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil, contract.ErrDispatchDenied
				}
				return nil, contract.ErrDispatchUnavailable
			}
			for i, ok := range eligible {
				if ok {
					allowedLogs = append(allowedLogs, q.Targets[i])
				}
			}
		}
		if sessionEnd.Before(q.ExpiresAt) {
			q.ExpiresAt = sessionEnd
		}
		if !q.ExpiresAt.After(time.Now()) || ctx.Err() != nil {
			return nil, contract.ErrDispatchDenied
		}
		policy, err := s.AI.Store.Policies(ctx, q.ClusterID)
		if err != nil {
			return nil, err
		}
		if policy.ClusterID != q.ClusterID || policy.Generation != q.Generation || policy.BindingID != q.BindingID || policy.Revision != q.PolicyRev {
			return nil, contract.ErrConflict
		}
		inCatalog := ai.InPersonalCatalog(policy, q, req.GrantID)
		var minimumBytes int64
		var bound bool
		if svc := s.AI.Investigations; model != nil && svc != nil && inCatalog {
			var route ai.Route
			route, bound = svc.SetupBound(ctx, q)
			if bound {
				minimumBytes = svc.MinimumRequestBytes(route, d, *model, agent.Config)
			}
		}
		e.BindingID, e.PolicyRev, e.Verdict = q.BindingID, q.PolicyRev, "allow"
		return map[string]any{
			"inCatalog": inCatalog, "minimumBytes": minimumBytes,
			"capacity": cap, "byteCeiling": min(agent.Config.MaxBytes, 1<<20), "providerBound": bound,
			"model": model, "agentId": q.AgentID, "agentRev": q.AgentRev, "level": d.Level, "expiresAt": q.ExpiresAt,
			"tools": q.Tools, "fields": q.Fields, "targets": q.Targets, "logTargets": allowedLogs,
		}, nil
	})
}
