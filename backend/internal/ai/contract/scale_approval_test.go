package contract

import (
	"errors"
	"github.com/google/uuid"
	"testing"
)

func TestScaleApprovalDigest(t *testing.T) {
	q, _ := ReadSelectors("investigate", "apps/v1/deployments/apps/web/uid")
	q.AccessID, q.AccessRev, q.ReadPrincipal = uuid.NewString(), 1, "user"
	p := Plan{Scope: q, ScaleLevel: 3, ApprovalEligible: true, Items: []PlanItem{{Verb: "scale", Ownership: "unmanaged", Scale: &ScaleChange{Current: 1, Desired: 2}, DryRun: []byte(`{"replicas":2}`)}}}
	if _, err := ScaleDigest(p); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Plan){
		"level two":         func(p *Plan) { p.ScaleLevel = 2 },
		"advisory":          func(p *Plan) { p.Advisory = true },
		"missing selection": func(p *Plan) { p.Scope.AccessID = "" },
		"managed":           func(p *Plan) { p.Items[0].Ownership = "autoscaled" },
		"missing dry run":   func(p *Plan) { p.Items[0].DryRun = nil },
	} {
		changed := p
		changed.Items = []PlanItem{p.Items[0]}
		mutate(&changed)
		if _, err := ScaleDigest(changed); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
