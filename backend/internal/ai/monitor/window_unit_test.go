package monitor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"k8s.io/client-go/rest"
)

func TestCollectionRule(t *testing.T) {
	const pod = "core/v1/pods/dev/web/u"
	const deployment = "apps/v1/deployments/dev/web/u"
	rule := contract.CollectionRule{Mode: "continuous", IntervalSeconds: 300, WindowSeconds: 60, SampleEvery: 2, MaxLines: 200, MaxBytes: 4096, MaxSeconds: 10}
	c := contract.MonitorConfig{Source: rule.Mode, Target: pod, Fields: []string{"logs", "output"}, Collection: &rule,
		Budget: contract.Usage{Bytes: 4096, BytesKnown: true, InputTokens: 100, InputKnown: true, OutputTokens: 100, OutputKnown: true, CostKnown: true, CostMicros: 1, Currency: "USD"}}
	now := time.Date(2026, 2, 1, 1, 4, 59, 999, time.FixedZone("local", 5*3600+45*60))
	if !ValidCollection(c) || WindowEnd(now, rule) != time.Date(2026, 1, 31, 19, 15, 0, 0, time.UTC) {
		t.Fatal("valid UTC collection rejected or misaligned")
	}
	for name, change := range map[string]func(*contract.MonitorConfig){
		"disabled":         func(c *contract.MonitorConfig) { c.Collection = nil },
		"wrong mode":       func(c *contract.MonitorConfig) { c.Source = "alert" },
		"unpinned":         func(c *contract.MonitorConfig) { c.Target = "core/v1/pods/dev/web/absent" },
		"deployment":       func(c *contract.MonitorConfig) { c.Target = deployment },
		"unapproved field": func(c *contract.MonitorConfig) { c.Fields = []string{"metadata", "output"} },
		"too frequent":     func(c *contract.MonitorConfig) { c.Collection.IntervalSeconds = 30 },
		"unaligned":        func(c *contract.MonitorConfig) { c.Collection.IntervalSeconds = 301 },
		"too slow":         func(c *contract.MonitorConfig) { c.Collection.IntervalSeconds = 7200 },
		"missing sample":   func(c *contract.MonitorConfig) { c.Collection.SampleEvery = 0 },
		"too sparse":       func(c *contract.MonitorConfig) { c.Collection.SampleEvery = 101 },
		"overlap":          func(c *contract.MonitorConfig) { c.Collection.WindowSeconds = 301 },
		"line rate":        func(c *contract.MonitorConfig) { c.Collection.MaxLines = 201 },
		"duration":         func(c *contract.MonitorConfig) { c.Collection.MaxSeconds = 31 },
		"over budget":      func(c *contract.MonitorConfig) { c.Collection.MaxBytes = 4097 },
		"free":             func(c *contract.MonitorConfig) { c.Budget.CostMicros = 0 },
		"missing tokens":   func(c *contract.MonitorConfig) { c.Budget.InputKnown = false },
	} {
		invalid, copyRule := c, rule
		invalid.Collection = &copyRule
		change(&invalid)
		if ValidCollection(invalid) {
			t.Errorf("accepted %s", name)
		}
	}
	c.Source, c.Target, c.Fields = "scheduled", deployment, []string{"output", "status"}
	rule = contract.CollectionRule{Mode: c.Source, IntervalSeconds: 86400, MaxSeconds: 30}
	if !ValidCollection(c) {
		t.Fatal("valid daily schedule rejected")
	}
	rule.MaxLines = 1
	if ValidCollection(c) {
		t.Fatal("scheduled log request allowed")
	}
}

type monitorLogClients struct {
	k8s.ClusterClients
	t       *testing.T
	host    string
	schemas int
	rotate  bool
}

func (f *monitorLogClients) RESTConfigForCluster(_ context.Context, cluster, user string, groups []string) (*rest.Config, error) {
	if cluster != "remote" || user != "kubecenter-monitor:watch" || len(groups) != 0 {
		f.t.Fatal("wrong delegation")
	}
	return &rest.Config{Host: f.host, QPS: -1}, nil
}
func (f *monitorLogClients) TargetSchemaFor(_ context.Context, cluster, user string, groups []string) (*k8s.TargetSchema, error) {
	if cluster != "remote" || user != "kubecenter-monitor:watch" || len(groups) != 0 {
		f.t.Fatal("wrong schema identity")
	}
	f.schemas++
	gen := "g"
	if f.rotate && f.schemas > 1 {
		gen = "replacement"
	}
	return &k8s.TargetSchema{ClusterID: cluster, Generation: gen}, nil
}

func TestMonitorLogSummary(t *testing.T) {
	end := time.Now().UTC().Truncate(time.Minute)
	start := end.Add(-time.Minute)
	c := contract.MonitorConfig{IdentityID: "watch", Source: "continuous", Target: "core/v1/pods/dev/web/u", Fields: []string{"logs", "output"},
		Collection: &contract.CollectionRule{Mode: "continuous", IntervalSeconds: 60, WindowSeconds: 60, SampleEvery: 1, MaxBytes: 1024, MaxLines: 100, MaxSeconds: 5},
		Budget:     contract.Usage{Bytes: 4096, BytesKnown: true, InputTokens: 100, InputKnown: true, OutputTokens: 100, OutputKnown: true, CostKnown: true, CostMicros: 1, Currency: "USD"}}
	m := contract.Monitor{OwnerID: "owner", ClusterID: "remote", Config: c}
	scope := contract.Scope{ActorID: "owner", ClusterID: "remote", Generation: "g", Fields: c.Fields, Targets: []string{c.Target}, Namespaces: []string{"dev"}, Tools: []string{"logs"},
		MaxBytes: c.Budget.Bytes, Profile: "balanced", Since: start, Until: end.Add(time.Minute), ExpiresAt: end.Add(time.Hour)}
	for _, test := range []string{"bounded", "replaced", "generation", "cluster", "sidecar", "revoked", "wrong-window"} {
		t.Run(test, func(t *testing.T) {
			var pods, logs atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Error("automatic write")
				}
				switch r.URL.Path {
				case "/api/v1/namespaces/dev/pods/web":
					n := pods.Add(1)
					uid, generation, containers := "u", 1, `{"name":"main"}`
					if test == "sidecar" {
						containers += `,{"name":"extra"}`
					}
					if n == 2 && test == "replaced" {
						uid = "other"
					}
					if n == 2 && test == "generation" {
						generation++
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"dev","name":"web","uid":"%s","generation":%d},"spec":{"containers":[%s]}}`, uid, generation, containers)
				case "/api/v1/namespaces/dev/pods/web/log":
					logs.Add(1)
					q := r.URL.Query()
					if q.Get("container") != "main" || q.Get("tailLines") != "100" || q.Get("limitBytes") != "1024" || q.Get("timestamps") != "true" || q.Get("sinceTime") != start.Format(time.RFC3339) || q.Has("follow") {
						t.Error("unbounded read", q)
					}
					fmt.Fprint(w, strings.Repeat(start.Format(time.RFC3339)+" ERROR private\n", 1000))
				default:
					t.Error("unexpected request", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			clients := &monitorLogClients{host: server.URL, t: t, rotate: test == "cluster"}
			d := contract.Decision{Allowed: test != "revoked", Scope: scope}
			if test == "wrong-window" {
				d.Scope.Since = start.Add(time.Second)
			}
			got, err := LogSummary(t.Context(), clients, m, d, start, end)
			if test == "bounded" {
				if err != nil || got != (contract.WindowSummary{Lines: 1, Errors: 1, Bytes: 1024, Truncated: true}) || pods.Load() != 2 || logs.Load() != 1 || clients.schemas != 2 {
					t.Fatalf("bounds or pin checks failed: %+v %v", got, err)
				}
				return
			}
			if err == nil || got != (contract.WindowSummary{}) {
				t.Fatalf("unexpected summary: %+v %v", got, err)
			}
			if (test == "sidecar" || test == "revoked" || test == "wrong-window") && logs.Load() != 0 {
				t.Fatal("unauthorized read")
			}
		})
	}
}
