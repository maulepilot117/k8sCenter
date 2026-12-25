package native

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

var errPodEvidence = errors.New("pod evidence unavailable")

func podContainers(pod *unstructured.Unstructured) (map[string]bool, error) {
	items, ok, err := unstructured.NestedSlice(pod.Object, "spec", "containers")
	if err != nil || !ok || len(items) == 0 {
		return nil, errPodEvidence
	}
	names := make(map[string]bool, len(items))
	for _, item := range items {
		c, _ := item.(map[string]any)
		name, _ := c["name"].(string)
		if name == "" || names[name] {
			return nil, errPodEvidence
		}
		names[name] = true
	}
	return names, nil
}

func logSource(ctx context.Context, client kubernetes.Interface, pod *unstructured.Unstructured, src ai.Source) (ai.Source, error) {
	names, err := podContainers(pod)
	if err != nil || len(names) != 1 || (src.Scope.Profile != "balanced" && src.Scope.Profile != "extended") {
		return ai.Source{}, errPodEvidence
	}
	var container string
	for name := range names {
		container = name
	}
	limit, lines := int64(64<<10), int64(200)
	if src.Scope.Profile == "balanced" {
		limit = 16 << 10
	}
	if src.Scope.MaxBytes > 0 {
		limit = min(limit, src.Scope.MaxBytes)
	}
	since := src.Scope.Since
	if since.IsZero() {
		since = src.ObservedAt.Add(-time.Hour)
	}
	if created := pod.GetCreationTimestamp().Time; created.After(since) {
		since = created
	}
	// SinceTime has second precision and no matching upper bound. Include
	// the first fractional second of a selection and filter every returned
	// line locally before projection. Preserve the default grant boundary.
	selected := !src.Scope.LogUntil.IsZero()
	if selected && (src.Scope.Since.IsZero() || src.Scope.LogUntil.Before(since) ||
		src.Scope.LogUntil.After(src.ObservedAt) || src.Scope.LogUntil.After(src.Scope.Until)) {
		return ai.Source{}, errPodEvidence
	}
	if !selected && since.Nanosecond() != 0 {
		since = since.Truncate(time.Second).Add(time.Second)
	}
	if since.After(src.ObservedAt) || (!src.Scope.Until.IsZero() && since.After(src.Scope.Until)) {
		return ai.Source{}, errPodEvidence
	}
	start := metav1.NewTime(since.UTC().Truncate(time.Second))
	stream, err := client.CoreV1().Pods(pod.GetNamespace()).GetLogs(pod.GetName(), &corev1.PodLogOptions{
		Container: container, TailLines: &lines, LimitBytes: &limit, SinceTime: &start, Timestamps: true,
	}).Stream(ctx)
	if err != nil {
		return ai.Source{}, errPodEvidence
	}
	defer stream.Close()
	raw, err := io.ReadAll(io.LimitReader(stream, limit))
	if err != nil || len(raw) == 0 && !selected {
		return ai.Source{}, errPodEvidence
	}
	src.Subresource = "log"
	received := time.Now().UTC()
	unavailable := func() (ai.Source, error) {
		if !src.Scope.Until.IsZero() && received.After(src.Scope.Until) {
			return ai.Source{}, errPodEvidence
		}
		src.ObservedAt = received
		src.Complete, src.Truncated, src.Raw = false, true, nil
		return src, nil
	}
	// A response touching either ceiling might be partial. Do not project a prefix.
	if len(raw) == 0 || int64(len(raw)) == limit || int64(bytes.Count(raw, []byte("\n"))) >= lines || raw[len(raw)-1] != '\n' {
		return unavailable()
	}
	var latest time.Time
	var sawStart bool
	var text bytes.Buffer
	for line := range bytes.SplitAfterSeq(raw, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		stamp, msg, ok := bytes.Cut(line, []byte(" "))
		ts, valid := ai.ParseLogTimestamp(string(stamp))
		if !ok || !valid {
			return ai.Source{}, errPodEvidence
		}
		if selected && (ts.Before(since) || ts.After(src.Scope.LogUntil)) {
			continue
		}
		if ts.Before(since) || ts.After(received) || (!src.Scope.Until.IsZero() && ts.After(src.Scope.Until)) {
			return ai.Source{}, errPodEvidence
		}
		if ts.After(latest) {
			latest = ts
		}
		sawStart = sawStart || ts.Equal(src.Scope.Since)
		text.Write(msg)
	}
	// Rotation can leave an apparently valid interior fragment. Require
	// both timestamps the operator selected, even for a one-line window.
	if selected && (!sawStart || !latest.Equal(src.Scope.LogUntil)) {
		return unavailable()
	}
	if latest.IsZero() {
		return ai.Source{}, errPodEvidence
	}
	src.ObservedAt, src.Raw = latest, text.Bytes()
	return src, nil
}
