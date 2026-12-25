package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"regexp"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var errorMarker = regexp.MustCompile(`(?i)\b(error|fatal|panic)\b`)

// SummarizeLogs counts the first and every Nth distinct record in [start,end).
// Lines skipped by filtering or deduplication still consume the read budget.
// No message or digest leaves the window.
func SummarizeLogs(raw []byte, rule contract.CollectionRule, start, end time.Time) (contract.WindowSummary, error) {
	if !start.Before(end) || rule.MaxBytes < 1 || rule.MaxBytes > 64<<10 || rule.MaxLines < 1 || rule.MaxLines > 200 || rule.SampleEvery < 1 || rule.SampleEvery > 100 {
		return contract.WindowSummary{}, contract.ErrDispatchDenied
	}
	raw = raw[:min(len(raw), rule.MaxBytes)]
	out := contract.WindowSummary{Bytes: len(raw), Truncated: len(raw) == rule.MaxBytes}
	type entry struct {
		at     time.Time
		digest [sha256.Size]byte
	}
	seen := make(map[entry]struct{})
	for n := 1; len(raw) > 0; n++ {
		line, rest, complete := bytes.Cut(raw, []byte("\n"))
		if !complete || n > rule.MaxLines {
			out.Truncated = true
			break
		}
		raw = rest
		if n == rule.MaxLines {
			out.Truncated = true
		}
		stamp, msg, ok := bytes.Cut(line, []byte(" "))
		ts, valid := ai.ParseLogTimestamp(string(stamp))
		if !ok || !valid {
			return contract.WindowSummary{}, errPodEvidence
		}
		if ts.Before(start) || !ts.Before(end) {
			continue
		}
		key := entry{ts, sha256.Sum256(msg)}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if (len(seen)-1)%rule.SampleEvery != 0 {
			continue
		}
		out.Lines++
		if errorMarker.Match(msg) {
			out.Errors++
		}
	}
	return out, nil
}

// MonitorLogs reads only as the installed delegate after the monitor service
// has checked both principals. The shared transport caps decompressed bodies,
// including errors, retries and the two name-addressed Pod reads.
func MonitorLogs(ctx context.Context, clients k8s.ClusterClients, m contract.Monitor, d contract.Decision, start, end time.Time) (contract.WindowSummary, error) {
	var zero contract.WindowSummary
	deny, unavailable := contract.ErrDispatchDenied, contract.ErrDispatchUnavailable
	c, s := m.Config, d.Scope
	r := c.Collection
	p, ok := parsePin(c.Target)
	router, configured := clients.(configRouter)
	if !configured || !ok || p.kind != "Pod" || p.uid == "absent" || c.IdentityID == "" ||
		!d.Allowed || s.ActorID != m.OwnerID || s.ClusterID != m.ClusterID || s.Generation == "" ||
		!slices.Equal(s.Targets, []string{c.Target}) || !slices.Contains(s.Namespaces, p.namespace) ||
		!slices.Equal(s.Tools, []string{"logs"}) || !slices.Equal(s.Fields, []string{"logs", "output"}) ||
		s.Profile != "balanced" && s.Profile != "extended" || !s.Since.Equal(start) || end.After(s.Until) ||
		s.ContextTarget != "" && s.ContextTarget != c.Target || !s.LogUntil.IsZero() && end.After(s.LogUntil) ||
		!s.ExpiresAt.After(time.Now()) || end.After(time.Now()) || !start.Before(end) ||
		r == nil || r.Mode != "continuous" || r.MaxBytes < 1 || int64(r.MaxBytes) > s.MaxBytes ||
		r.MaxLines < 1 || r.MaxLines > 200 || ctx.Err() != nil {
		return zero, deny
	}
	var tool ai.Tool
	for _, candidate := range ai.NativeTools() {
		if candidate.ID == "logs" && candidate.Version == 1 {
			tool = candidate
			break
		}
	}
	if int64(r.MaxBytes) > tool.MaxBytes || r.MaxSeconds < 1 || tool.MaxSeconds < 1 {
		return zero, deny
	}
	duration := time.Duration(min(tool.MaxSeconds, r.MaxSeconds)) * time.Second
	ctx, cancel := context.WithTimeout(ctx, min(duration, time.Until(s.ExpiresAt)))
	defer cancel()
	delegate := "kubecenter-monitor:" + c.IdentityID
	current := func() bool {
		schema, err := router.TargetSchemaFor(ctx, m.ClusterID, delegate, nil)
		return err == nil && schema != nil && schema.ClusterID == m.ClusterID && schema.Generation == s.Generation
	}
	if !current() {
		return zero, deny
	}
	cfg, err := router.RESTConfigForCluster(ctx, m.ClusterID, delegate, nil)
	if err != nil || cfg == nil {
		return zero, unavailable
	}
	httpClient, err := collectionClient(cfg)
	if err != nil {
		return zero, unavailable
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return zero, unavailable
	}
	pod, err := p.readPinned(ctx, dyn)
	if err != nil {
		return zero, deny
	}
	names, err := podContainers(pod)
	if err != nil || len(names) != 1 {
		return zero, deny
	}
	var container string
	for name := range names {
		container = name
	}
	client, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return zero, unavailable
	}
	limit, lines := int64(r.MaxBytes), int64(r.MaxLines)
	if s.Profile == "balanced" {
		limit = min(limit, 16<<10)
	}
	since := metav1.NewTime(start.UTC())
	stream, err := client.CoreV1().Pods(p.namespace).GetLogs(p.name, &corev1.PodLogOptions{
		Container: container, SinceTime: &since, Timestamps: true, LimitBytes: &limit, TailLines: &lines,
	}).Stream(ctx)
	if err != nil {
		return zero, unavailable
	}
	defer stream.Close()
	raw, err := io.ReadAll(io.LimitReader(stream, limit))
	if err != nil {
		return zero, unavailable
	}
	after, err := p.readPinned(ctx, dyn)
	if err != nil || after.GetGeneration() != pod.GetGeneration() || !current() || ctx.Err() != nil || !s.ExpiresAt.After(time.Now()) {
		return zero, deny
	}
	rule := *r
	rule.MaxBytes = int(limit)
	return SummarizeLogs(raw, rule, start, end)
}
