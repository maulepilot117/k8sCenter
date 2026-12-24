package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const projectionPod = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"dev","uid":"uid1","annotations":{"key":"Bearer sentinel-do-not-send"}},"spec":{"containers":[{"name":"web","env":[{"name":"PASSWORD","value":"sentinel-do-not-send"}]}]},"status":{"phase":"Running"}}`

func projectionFixture(profile, kind string, raw []byte) (contract.Decision, Source) {
	now := time.Now().UTC()
	s := contract.Scope{
		ActorID: "alice", SessionID: "session", ClusterID: "local", BindingID: "registration", Generation: "local", PolicyRev: 2,
		RouteID: "gateway", RouteRev: 3, AgentID: "review", AgentRev: 1, Model: "m", Profile: profile,
		Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/web/uid1"}, Tools: []string{"diagnose"},
		Fields:    []string{"metadata", "status", "workload", "diff", "metrics", "event", "graph", "check", "logs", "prompt", "paste", "instructions", "tool", "error", "memory", "output", "attachment", "configMap.data.public"},
		ExpiresAt: now.Add(time.Hour),
	}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{"alice"}, Profile: profile, Namespaces: s.Namespaces, Targets: s.Targets, Fields: s.Fields, Tools: s.Tools, ExpiresAt: s.ExpiresAt}
	d := Decide(s, []contract.Policy{rule})
	src := Source{Kind: kind, Scope: s, Target: s.Targets[0], Verb: "get", ObservedAt: now, Complete: true, Raw: raw}
	if kind == "tool" {
		src.Tool = "diagnose"
	}
	switch kind {
	case "logs":
		src.Subresource = "log"
	case "prompt", "paste", "instructions", "tool", "error", "memory", "output", "attachment":
		src.Verb = "read"
		src.Target = ""
	}
	return d, src
}

func TestAIProjection(t *testing.T) {
	const graph = `{"target":"core/v1/pods/dev/web/uid1","nodeCount":2,"edgeCount":1}`
	for _, profile := range []string{"restricted", "balanced", "extended"} {
		t.Run(profile, func(t *testing.T) {
			for _, tc := range []struct {
				kind, raw string
				allow     bool
			}{
				{"object", projectionPod, true},
				{"object", `{"kind":"Secret","apiVersion":"v1","data":{"key":"sentinel-do-not-send"}}`, false},
				{"diff", `{"before":` + projectionPod + `,"after":` + projectionPod + `}`, profile != "restricted"},
				{"logs", "pod web restarted", profile != "restricted"},
				{"logs", "Authorization: Bearer sentinel-do-not-send", false},
				{"attachment", "\xff\x00sentinel-do-not-send", false},
				{"graph", graph, true},
				{"unknown", "sentinel-do-not-send", false},
			} {
				d, s := projectionFixture(profile, tc.kind, []byte(tc.raw))
				if tc.kind == "graph" {
					s.Complete = false
				}
				if tc.kind == "attachment" {
					s.MediaType = "text/plain"
				}
				e, err := Project(d, s)
				if (err == nil) != tc.allow || e.Available != tc.allow || (len(e.Sanitized) > 0) != tc.allow {
					t.Errorf("%s: available=%v err=%v", tc.kind, e.Available, err)
				}
				if bytes.Contains(e.Sanitized, []byte("sentinel-do-not-send")) {
					t.Errorf("credential exposed in %s", tc.kind)
				}
				if tc.kind == "graph" && !e.Incomplete {
					t.Error("partial graph lost incomplete marker")
				}
			}
		})
	}
}

func TestAIProjectionScope(t *testing.T) {
	for name, mutate := range map[string]func(*contract.Decision, *Source){
		"denied":          func(d *contract.Decision, _ *Source) { d.Allowed = false },
		"disabled":        func(d *contract.Decision, _ *Source) { d.Level = 0 },
		"unknown profile": func(d *contract.Decision, s *Source) { d.Scope.Profile = "other"; s.Scope = d.Scope },
		"binding":         func(_ *contract.Decision, s *Source) { s.Scope.BindingID = "new" },
		"route":           func(_ *contract.Decision, s *Source) { s.Scope.RouteRev++ },
		"actor":           func(_ *contract.Decision, s *Source) { s.Scope.ActorID = "bob" },
		"target":          func(_ *contract.Decision, s *Source) { s.Target = "core/v1/pods/dev/web/uid2" },
		"verb":            func(_ *contract.Decision, s *Source) { s.Verb = "create" },
		"subresource":     func(_ *contract.Decision, s *Source) { s.Subresource = "exec" },
		"expired":         func(d *contract.Decision, s *Source) { d.Scope.ExpiresAt = time.Now(); s.Scope = d.Scope },
		"outside window": func(d *contract.Decision, s *Source) {
			d.Scope.Since = s.ObservedAt.Add(time.Minute)
			s.Scope = d.Scope
		},
		"no logs grant": func(d *contract.Decision, s *Source) { d.Scope.Fields = []string{"status"}; s.Scope = d.Scope },
		"small budget":  func(d *contract.Decision, s *Source) { d.Scope.MaxBytes = 1; s.Scope = d.Scope },
		"truncated":     func(_ *contract.Decision, s *Source) { s.Truncated = true },
		"incomplete":    func(_ *contract.Decision, s *Source) { s.Complete = false },
		"oversize":      func(_ *contract.Decision, s *Source) { s.Raw = bytes.Repeat([]byte("x"), (1<<20)+1) },
	} {
		t.Run(name, func(t *testing.T) {
			d, s := projectionFixture("balanced", "logs", []byte("web restarted"))
			mutate(&d, &s)
			if e, err := Project(d, s); err == nil || e.Available || len(e.Sanitized) != 0 {
				t.Fatal("accepted invalid scope or source")
			}
		})
	}
}

func TestAIProjectionLineage(t *testing.T) {
	d, s := projectionFixture("balanced", "logs", []byte("web restarted"))
	first, err := Project(d, s)
	if err != nil || !first.Available || !validUUID(first.ID) || first.Subresource != "log" || first.Verb != "get" || first.Target != s.Target || !first.ObservedAt.Equal(s.ObservedAt) {
		t.Fatalf("missing provenance: %v", err)
	}
	s.Raw[0] = 'x'
	s.Scope.Fields[0] = "other"
	if string(first.Sanitized) != "web restarted" || first.Scope.Fields[0] != "metadata" || d.Scope.Fields[0] != "metadata" {
		t.Fatal("caller mutated authorized evidence or decision")
	}
	s = Source{Kind: "output", Scope: d.Scope, Verb: "read", ObservedAt: time.Now(), Complete: true, Raw: []byte("restarted"), Contributors: []Evidence{first}}
	second, err := Project(d, s)
	if err != nil {
		t.Fatal(err)
	}
	s.Contributors = []Evidence{first, second}
	last, err := Project(d, s)
	if err != nil || !slices.Equal(last.EvidenceIDs, []string{first.ID, second.ID}) {
		t.Fatalf("lost lineage %v %v", last.EvidenceIDs, err)
	}
	s.Contributors[0].Scope.ActorID = "other"
	if _, err := Project(d, s); err == nil {
		t.Fatal("mixed scopes")
	}
}

func TestAIProjectionBounds(t *testing.T) {
	for _, tc := range []struct {
		profile string
		limit   int
	}{
		{"balanced", 16 << 10}, {"extended", 64 << 10},
	} {
		raw := bytes.Repeat([]byte("web ok. "), tc.limit/8)
		d, s := projectionFixture(tc.profile, "logs", raw)
		if e, err := Project(d, s); err != nil || !bytes.Equal(raw, e.Sanitized) {
			t.Errorf("bounded %s logs rejected", tc.profile)
		}
		s.Raw = append(s.Raw, 'x')
		if e, err := Project(d, s); err == nil || len(e.Sanitized) > 0 {
			t.Error("oversize log excerpt was released")
		}
	}
	d, s := projectionFixture("extended", "output", nil)
	for _, chunks := range [][][]byte{
		nil, {nil}, make([][]byte, 4097), {make([]byte, 1<<20), []byte("tail")},
		{[]byte("ok"), []byte{0xff}}, {[]byte("pass"), []byte("word=unsafe")},
	} {
		if e, err := ProjectStream(d, s, chunks); err == nil || e.Available || len(e.Sanitized) != 0 {
			t.Error("invalid stream released")
		}
	}
	s.Raw = []byte("two representations")
	if _, err := ProjectStream(d, s, [][]byte{[]byte("message")}); err == nil {
		t.Fatal("ambiguous source")
	}
	d, s = projectionFixture("restricted", "tool", []byte("healthy"))
	s.Tool = "not-granted"
	if _, err := Project(d, s); err == nil {
		t.Fatal("unapproved tool")
	}
	d, s = projectionFixture("extended", "attachment", []byte("hello"))
	for _, media := range []string{"", "application/octet-stream", "text/html"} {
		s.MediaType = media
		if _, err := Project(d, s); err == nil {
			t.Fatal("accepted unsupported format")
		}
	}
}

func TestAIProjectionInheritedLimits(t *testing.T) {
	d, s := projectionFixture("restricted", "graph", []byte(`{"target":"core/v1/pods/dev/web/uid1","nodeCount":2,"edgeCount":1}`))
	s.Truncated = true
	parent, err := Project(d, s)
	if err != nil {
		t.Fatal(err)
	}
	child := Source{Kind: "output", Scope: d.Scope, ObservedAt: time.Now().UTC(), Verb: "read", Raw: []byte("two known nodes"), Complete: true, Contributors: []Evidence{parent}}
	e, err := Project(d, child)
	if err != nil || !e.Truncated || !e.Incomplete {
		t.Fatal("partial input presented as complete")
	}
	for _, change := range []func(*Evidence){
		func(p *Evidence) { p.ID = "invalid" },
		func(p *Evidence) { p.Available = false },
		func(p *Evidence) { p.EvidenceIDs = []string{"invalid"} },
		func(p *Evidence) { p.Scope.Generation = "new" },
		func(p *Evidence) { p.ObservedAt = child.ObservedAt.Add(time.Minute) },
	} {
		changed := parent
		change(&changed)
		child.Contributors = []Evidence{changed}
		if _, err := Project(d, child); err == nil {
			t.Fatal("accepted invalid lineage")
		}
	}
}

func TestAIProjectionConfigMap(t *testing.T) {
	for _, tc := range []struct {
		profile, key, value string
		allow               bool
	}{
		{"extended", "public", "blue", true},
		{"extended", "otpCode", "123456", false},
		{"extended", "mfaCode", "123456", false},
		{"balanced", "public", "blue", false},
		{"restricted", "public", "blue", false},
		{"extended", "redis.conf", "requirepass demo-only", false},
		{"extended", "privateKey", "blue", false},
		{"extended", "public", "abcdef.0123456789abcdef", false},
	} {
		d, s := projectionFixture(tc.profile, "object", nil)
		s.Target = "core/v1/configmaps/dev/web/uid1"
		d.Scope.Targets = []string{s.Target}
		d.Scope.Fields = []string{"configMap.data." + tc.key}
		s.Scope = d.Scope
		s.Raw = fmt.Appendf(nil, `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"web","namespace":"dev","uid":"uid1"},"data":{%q:%q,"hidden":"never-shared"}}`, tc.key, tc.value)
		e, err := Project(d, s)
		if (err == nil) != tc.allow || (tc.allow && string(e.Sanitized) != `{"data":{"public":"blue"}}`) || (!tc.allow && len(e.Sanitized) > 0) {
			t.Errorf("unexpected %s projection for %s", tc.profile, tc.key)
		}
	}
}

func TestAIProjectionCompoundCode(t *testing.T) {
	d, s := projectionFixture("restricted", "paste", []byte(`{"mfaCode":"123456"}`))
	if e, err := Project(d, s); err == nil || e.Available || len(e.Sanitized) != 0 {
		t.Fatal("released labeled authentication code")
	}
}

func TestAIProjectionText(t *testing.T) {
	for _, kind := range []string{"prompt", "paste", "instructions", "tool", "error", "memory", "output", "attachment"} {
		d, s := projectionFixture("restricted", kind, []byte("pod web restarted"))
		if kind == "attachment" {
			s.MediaType = "text/plain"
		}
		if _, err := Project(d, s); err != nil {
			t.Errorf("clean %s rejected", kind)
		}
		s.Raw = []byte("password=sentinel-do-not-send")
		e, err := Project(d, s)
		wire, _ := json.Marshal(s)
		if err == nil || e.Available || bytes.Contains(append(wire, fmt.Appendf(nil, "%v %#v %v", s, s, err)...), []byte("sentinel-do-not-send")) {
			t.Errorf("%s unsafe diagnostic", kind)
		}
	}
}
