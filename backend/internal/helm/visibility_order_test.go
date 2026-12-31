package helm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
)

type unorderedChecks struct{ first, second error }

func (c unorderedChecks) CanAccess(ctx context.Context, _ string, _ string, _ []string, _, _, ns string) (bool, error) {
	switch ns {
	case "first":
		select {
		case <-time.After(15 * time.Millisecond):
			return false, c.first
		case <-ctx.Done():
			return false, ctx.Err()
		}
	case "second":
		return false, c.second
	default:
		return true, nil
	}
}

func TestVisibilityReportsFirstCandidateError(t *testing.T) {
	checks := unorderedChecks{errors.New("first unavailable"), errors.New("second unavailable")}
	got, admin, err := NewVisibility(checks).SecretNamespaces(t.Context(), &auth.User{KubernetesUsername: "reader"}, []string{"ok", "first", "second"})
	if !errors.Is(err, checks.first) || got != nil || admin {
		t.Fatalf("got %v, admin %t, err %v", got, admin, err)
	}
}
