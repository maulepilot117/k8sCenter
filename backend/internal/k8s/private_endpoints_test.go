package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttest "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/store"
)

func privateRuleForTest(url, cidr string) string {
	return fmt.Sprintf(`{"url":%q,"caSHA256":"%x","cidrs":[%q]}`, url, sha256.Sum256([]byte("trusted-CA")), cidr)
}

func TestPrivateEndpointsScoped(t *testing.T) {
	const host = "https://10.24.3.1:6443"
	rule := privateRuleForTest(host, "10.24.3.0/24")
	p, err := ParsePrivateEndpoints("[" + rule + "]")
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"null", "[]x", "[" + rule + "," + rule + "]", `[{"unexpected":true}]`, "[" + privateRuleForTest("http://api:6443", "10.0.0.0/8") + "]", "[" + privateRuleForTest("https://api", "10.0.0.0/8") + "]", "[" + privateRuleForTest(host, "0.0.0.0/0") + "]", "[" + privateRuleForTest(host, "127.0.0.1/32") + "]", "[" + privateRuleForTest(host, "10.0.0.0/7") + "]"} {
		if _, err := ParsePrivateEndpoints(invalid); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	if err := ValidateRemoteURL(host); err == nil {
		t.Fatal("other outbound destinations must remain strict")
	}
	ctx := t.Context()
	for _, tc := range []struct {
		url, ca  string
		insecure bool
	}{
		{host, "untrusted", false}, {host, "trusted-CA", true}, {host + "/path", "trusted-CA", false}, {"https://10.24.3.1:443", "trusted-CA", false}, {"https://10.24.3.2:6443", "trusted-CA", false}, {"https://user@10.24.3.1:6443", "trusted-CA", false},
	} {
		if _, err := p.remoteConfig(ctx, tc.url, "token", []byte(tc.ca), tc.insecure); err == nil {
			t.Errorf("accepted %#v", tc)
		}
	}
	r := p.rules["10.24.3.1:6443"]
	for _, bad := range []string{"10.24.4.1", "203.0.113.1", "127.0.0.1", "169.254.169.254", "::", "100.64.0.1", "64:ff9b::a18:301"} {
		if err := r.checkResolved([]net.IPAddr{{IP: net.ParseIP("10.24.3.1")}, {IP: net.ParseIP(bad)}}); err == nil {
			t.Fatalf("mixed result accepted %s", bad)
		}
	}
	if r.checkResolved(nil) == nil {
		t.Fatal("empty DNS result")
	}
	if err := r.checkResolved([]net.IPAddr{{IP: net.ParseIP("10.24.3.1")}, {IP: net.ParseIP("10.24.3.2")}}); err != nil {
		t.Fatal(err)
	}
	rec := testClusterRecord(t, time.Now())
	rec.APIServerURL = host
	rec.AllowInsecureTLS = false
	rec.CAData, err = store.Encrypt([]byte("trusted-CA"), testClusterEncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	cr := newRemoteTestRouter(&fakeClusterGetter{record: rec})
	if _, err := cr.registrationConfig(ctx, rec.ID); err == nil {
		t.Fatal("default accepted private address")
	}
	cr.SetPrivateEndpoints(p)
	cfg, err := cr.registrationConfig(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := cr.StreamTransportFor(ctx, rec.ID, "alice", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Insecure || reflect.ValueOf(cfg.Dial).Pointer() == reflect.ValueOf(StrictDialContext).Pointer() || reflect.ValueOf(st.dial).Pointer() != reflect.ValueOf(cfg.Dial).Pointer() {
		t.Fatal("stream and REST did not share approved dialer")
	}
	if _, err = st.dialStream(ctx, "tcp", "10.24.3.2:6443"); err == nil {
		t.Fatal("dial changed destination")
	}
}

func TestCredentialEvictionClosesStreams(t *testing.T) {
	cr := newRemoteTestRouter(&fakeClusterGetter{record: testClusterRecord(t, time.Now())})
	ctx := t.Context()
	st, err := cr.StreamTransportFor(ctx, "remote-1", "alice", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := newFakePortForwardServer(t, "")
	st.cfg.Host = srv.URL
	st.cfg.CAData = serverCAPEM(srv.Server)
	st.cfg.Insecure = false
	st.dial = plainDial
	tunnel, err := st.PortForward(ctx, "kube-system", "hubble-relay-abcde", 4245)
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	cr.EvictCluster("remote-1")
	select {
	case <-tunnel.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("retired tunnel remained open")
	}
	if _, err := st.dialStream(ctx, "tcp", srv.Listener.Addr().String()); err == nil {
		t.Fatal("retired stream reconnected")
	}
	if _, err := cr.credentialContext("remote-1", 0); err == nil {
		t.Fatal("late client used retired generation")
	}
}

func TestCredentialEvictionCancelsHTTP(t *testing.T) {
	cr := newRemoteTestRouter(&fakeClusterGetter{record: testClusterRecord(t, time.Now())})
	cfg, err := cr.registrationConfig(t.Context(), "remote-1")
	if err != nil {
		t.Fatal(err)
	}
	next := &credentialHTTPTest{started: make(chan struct{})}
	rt := cfg.WrapTransport(next)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", cfg.Host, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := rt.RoundTrip(req); done <- err }()
	<-next.started
	cr.EvictCluster("remote-1")
	if err := <-done; err != context.Canceled {
		t.Fatalf("request not closed by eviction: %v", err)
	}
	if _, err := rt.RoundTrip(req); err != context.Canceled {
		t.Fatal("retired credential reused")
	}
}

type credentialHTTPTest struct{ started chan struct{} }

func (t *credentialHTTPTest) RoundTrip(r *http.Request) (*http.Response, error) {
	close(t.started)
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestCredentialPinRequiresAuthenticatedUserAndMarker(t *testing.T) {
	cs := fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "ns1"}})
	user := "system:anonymous"
	cs.PrependReactor("create", "selfsubjectreviews", func(clienttest.Action) (bool, runtime.Object, error) {
		return true, &authnv1.SelfSubjectReview{Status: authnv1.SelfSubjectReviewStatus{UserInfo: authnv1.UserInfo{Username: user, UID: "sa1"}}}, nil
	})
	if _, err := credentialPin(t.Context(), cs); err == nil {
		t.Fatal("anonymous identity accepted")
	}
	user = "system:serviceaccount:access:reader"
	got, err := credentialPin(t.Context(), cs)
	if err != nil || got != (store.CredentialPin{Marker: "ns1", Username: user, UID: "sa1"}) {
		t.Fatalf("pin=%v err=%v", got, err)
	}
	if err := cs.CoreV1().Namespaces().Delete(t.Context(), "kube-system", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialPin(t.Context(), cs); err == nil {
		t.Fatal("missing marker accepted")
	}
}

func TestFirstRotationAfterRegistrationTokenExpiry(t *testing.T) {
	rec := testClusterRecord(t, time.Now())
	rec.AuthType = "token"
	rec.AllowInsecureTLS = false
	var err error
	rec.CAData, err = store.Encrypt([]byte("CA"), testClusterEncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	pin := store.CredentialPin{Marker: "ns-uid", Username: "request", UID: "sa-uid"}
	rec.CredentialPin = pin
	cr := newRemoteTestRouter(&fakeClusterGetter{record: rec})
	identify := func(_ context.Context, c *rest.Config) (store.CredentialPin, error) {
		if c.BearerToken != "replacement" {
			return store.CredentialPin{}, context.DeadlineExceeded
		}
		return pin, nil
	}
	got, err := cr.verifyReplacement(t.Context(), rec, "replacement", identify)
	if err != nil || got != pin {
		t.Fatalf("persisted pin should suffice after expiry: %v", err)
	}
	rec.CredentialPin.Marker = "other"
	if _, err := cr.verifyReplacement(t.Context(), rec, "replacement", identify); err == nil {
		t.Fatal("accepted different marker")
	}
	rec.CredentialPin = store.CredentialPin{}
	if _, err := cr.verifyReplacement(t.Context(), rec, "replacement", identify); err != context.DeadlineExceeded {
		t.Fatal("legacy target did not require live original credential")
	}
}
