package k8s

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestEventHandlersResumeAfterWatchInterruption(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p", ResourceVersion: "1"}}
	cs := fake.NewSimpleClientset(pod)
	watches := make(chan *watch.RaceFreeFakeWatcher, 2)
	cs.PrependWatchReactor("pods", func(a kt.Action) (bool, watch.Interface, error) {
		w := watch.NewRaceFreeFake()
		select {
		case watches <- w:
		case <-ctx.Done():
			return true, nil, ctx.Err()
		}
		return true, w, nil
	})
	m := NewInformerManager(cs, nil, testLogger())
	changed := make(chan string, 4)
	m.RegisterEventHandlers(func(event, kind, ns, name string, obj any) {
		select {
		case changed <- event + "/" + obj.(*corev1.Pod).ResourceVersion:
		case <-ctx.Done():
		}
	})
	inf := m.Factory().Core().V1().Pods().Informer()
	go inf.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), inf.HasSynced) {
		t.Fatal(ctx.Err())
	}
	for _, rv := range []string{"2", "3"} {
		var w *watch.RaceFreeFakeWatcher
		select {
		case w = <-watches:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		p := pod.DeepCopy()
		p.ResourceVersion = rv
		w.Modify(p)
		select {
		case event := <-changed:
			if event != "MODIFIED/"+rv {
				t.Fatalf("unexpected event %s", event)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		w.Stop()
	}
}

func TestRemoteClientChurnAndEviction(t *testing.T) {
	c := NewClusterRouter(nil, nil, "", testLogger())
	registration := errors.New("registration no longer available")
	c.clusterStore = &fakeClusterGetter{err: registration}
	expiry := time.Now().Add(time.Hour)
	for i := range 1000 {
		key := "remote\x00" + cacheKey(fmt.Sprint(i), nil)
		c.remoteCache.Store(key, cachedClient{clientset: &kubernetes.Clientset{}, expiresAt: expiry})
		c.remoteDynCache.Store(key, cachedDynClient{expiresAt: expiry})
		c.schemaCache.put(schemaCacheKey{clusterID: "remote", identity: key}, &schemaCacheEntry{expiresAt: expiry})
	}
	c.EvictCluster("remote")
	for i := range 1000 {
		key := "remote\x00" + cacheKey(fmt.Sprint(i), nil)
		if _, ok := c.remoteCache.Load(key); ok {
			t.Fatal("typed client retained")
		}
		if _, ok := c.remoteDynCache.Load(key); ok {
			t.Fatal("dynamic client retained")
		}
		if _, ok := c.schemaCache.get(schemaCacheKey{clusterID: "remote", identity: key}, time.Now()); ok {
			t.Fatal("schema retained")
		}
	}
	expired := time.Now().Add(-time.Minute)
	key := "remote\x00" + cacheKey("expired", nil)
	c.remoteCache.Store(key, cachedClient{expiresAt: expired})
	c.remoteDynCache.Store(key, cachedDynClient{expiresAt: expired})
	for _, username := range []string{"0", "expired"} {
		if _, err := c.ClientForCluster(t.Context(), "remote", username, nil); !errors.Is(err, registration) {
			t.Fatal(err)
		}
		if _, err := c.DynamicClientForCluster(t.Context(), "remote", username, nil); !errors.Is(err, registration) {
			t.Fatal(err)
		}
	}
}
