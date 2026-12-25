package worker

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"testing"
)

type investigationClient struct {
	*scriptedClient
	steps []string
}

func (c *investigationClient) Next(context.Context, contract.WorkerGrant) (string, error) {
	if len(c.steps) == 0 {
		return "investigate", nil
	}
	step := c.steps[0]
	c.steps = c.steps[1:]
	return step, nil
}
func (c *investigationClient) Dispatch(context.Context, contract.WorkerGrant) error {
	c.dispatches++
	return nil
}
func TestInvestigationLoop(t *testing.T) {
	for _, tc := range []struct {
		actions []string
		calls   int
		fail    bool
	}{
		{[]string{"investigate", "investigate", "parked"}, 2, false},
		{[]string{"investigate", "delegate"}, 1, true},
		{nil, 16, true},
	} {
		g := testGrant()
		c := &investigationClient{&scriptedClient{t: t}, tc.actions}
		err := runJob(t.Context(), c, &g)
		if (err != nil) != tc.fail || c.dispatches != tc.calls || c.finishes != 0 || c.events != 0 {
			t.Fatalf("calls=%d finishes=%d events=%d err=%v", c.dispatches, c.finishes, c.events, err)
		}
	}
}
