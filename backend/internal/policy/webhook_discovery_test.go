package policy

import (
	"context"
	"errors"
	"testing"

	admission "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

func TestWebhookDiscoveryOneReadPerCollection(t *testing.T) {
	for _, tc := range []struct {
		name           string
		denied         string
		onlyGatekeeper bool
		wantK, wantG   int
		nsK, nsG       string
	}{
		{"both", "", false, 3, 4, "first", "first"},
		{"single", "", true, 0, 4, "", "first"},
		{"only mutating", "validatingwebhookconfigurations", false, 1, 2, "second", "third"},
		{"only validating", "mutatingwebhookconfigurations", false, 2, 2, "first", "first"},
		{"neither", "*", false, 0, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := func(namespace string) admission.WebhookClientConfig {
				return admission.WebhookClientConfig{Service: &admission.ServiceReference{Namespace: namespace}}
			}
			c := fake.NewSimpleClientset(
				&admission.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "KyVerno-GateKEEPER"}, Webhooks: []admission.ValidatingWebhook{{}, {ClientConfig: svc("first")}}},
				&admission.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "kyverno"}, Webhooks: []admission.MutatingWebhook{{ClientConfig: svc("second")}}},
				&admission.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "gatekeeper"}, Webhooks: []admission.MutatingWebhook{{ClientConfig: svc("third")}, {ClientConfig: svc("fourth")}}},
				&admission.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Webhooks: []admission.MutatingWebhook{{ClientConfig: svc("other")}}},
			)
			if tc.denied != "" {
				c.PrependReactor("list", tc.denied, func(kt.Action) (bool, runtime.Object, error) { return true, nil, errors.New("unreadable") })
			}
			k, g := &EngineDetail{Available: true}, &EngineDetail{Available: true}
			if tc.onlyGatekeeper {
				k = nil
			}
			detectWebhooks(context.Background(), c, k, g)
			if k != nil && (k.Namespace != tc.nsK || k.Webhooks != tc.wantK) {
				t.Errorf("kyverno = %+v", k)
			}
			if g.Namespace != tc.nsG || g.Webhooks != tc.wantG {
				t.Errorf("gatekeeper = %+v", g)
			}
			if a := c.Actions(); len(a) != 2 || a[0].GetResource().Resource != "validatingwebhookconfigurations" || a[1].GetResource().Resource != "mutatingwebhookconfigurations" {
				t.Fatalf("unexpected calls: %v", a)
			}
		})
	}
}
