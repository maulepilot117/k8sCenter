package worker

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"testing"
	"testing/synctest"
)

type monitorClient struct{ *scriptedClient }

func (*monitorClient) Next(context.Context, contract.WorkerGrant) (string, error) {
	return "monitor", nil
}

func TestAIWorkerMonitor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &monitorClient{&scriptedClient{t: t}}
		grant := testGrant()
		if err := runJob(t.Context(), c, &grant); err != nil {
			t.Fatal(err)
		}
		if c.dispatches != 1 || c.renewals == 0 || c.finishes != 0 || c.events != 0 {
			t.Fatal("unexpected monitor lifecycle", c.scriptedClient)
		}
	})
}
