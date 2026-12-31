package topology

import (
	"fmt"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

func TestServiceSelectorsKeepOrderAndVisibility(t *testing.T) {
	nodes := map[string]*Node{}
	var pods []*corev1.Pod
	var services []*corev1.Service
	for _, id := range []string{"z", "no-value", "hidden", "a", "m"} {
		labels := map[string]string{"app": "x", "tier": ""}
		if id == "no-value" {
			delete(labels, "tier")
		}
		if id == "m" {
			labels["app"] = "y"
		}
		pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(id), Labels: labels}})
		if id != "hidden" {
			nodes[id] = &Node{}
		}
	}
	for _, id := range []string{"s2", "hidden-svc", "empty", "s1"} {
		selectors := map[string]string{"app": "x", "tier": ""}
		if id == "empty" {
			selectors = nil
		}
		services = append(services, &corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: types.UID(id)}, Spec: corev1.ServiceSpec{Selector: selectors}})
		if id != "hidden-svc" {
			nodes[id] = &Node{}
		}
	}
	want := []Edge{{Source: "s2", Target: "z", Type: EdgeSelector}, {Source: "s2", Target: "a", Type: EdgeSelector}, {Source: "s1", Target: "z", Type: EdgeSelector}, {Source: "s1", Target: "a", Type: EdgeSelector}}
	if got := buildServiceSelectorEdges(services, pods, nodes); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected edges: %+v", got)
	}
}

func TestSelectorParityAtNodeLimit(t *testing.T) {
	nodes := map[string]*Node{}
	var pods []*corev1.Pod
	var services []*corev1.Service
	for i := range maxNodes - 300 {
		id := fmt.Sprint("p", i)
		pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(id), Labels: map[string]string{"app": fmt.Sprint(i % 71), "shared": "yes"}}})
		nodes[id] = &Node{}
	}
	var want []Edge
	for i := range 300 {
		id := fmt.Sprint("s", i)
		selector := map[string]string{"app": fmt.Sprint(i % 80), "shared": "yes"}
		if i == 0 {
			delete(selector, "app")
		}
		services = append(services, &corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: types.UID(id)}, Spec: corev1.ServiceSpec{Selector: selector}})
		nodes[id] = &Node{}
		reference := labels.Set(selector).AsSelector()
		for _, pod := range pods {
			if reference.Matches(labels.Set(pod.Labels)) {
				want = append(want, Edge{Source: id, Target: string(pod.UID), Type: EdgeSelector})
			}
		}
	}
	if !reflect.DeepEqual(buildServiceSelectorEdges(services, pods, nodes), want) {
		t.Fatal("selector order or membership changed at graph limit")
	}
}

func TestSparseSelectorsDoNotReserveAnEntireGraph(t *testing.T) {
	nodes := map[string]*Node{"svc": {}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "only"}}}
	var pods []*corev1.Pod
	for i := range maxNodes - 2 {
		uid := fmt.Sprint(i)
		nodes[uid] = &Node{}
		pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid)}})
	}
	pods[0].Labels = map[string]string{"app": "only"}
	for _, svcs := range [][]*corev1.Service{{svc}, {svc, &corev1.Service{}}} {
		got := buildServiceSelectorEdges(svcs, pods, nodes)
		if len(got) != 1 || cap(got) > 16 {
			t.Fatalf("one match retained capacity for %d edges", cap(got))
		}
	}
}
