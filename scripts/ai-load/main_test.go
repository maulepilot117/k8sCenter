package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The transport models only the adapter boundary. Run the entire 48h schedule
// on Go's virtual monotonic clock, without opening sockets or a shorter mode.
type simulatedFixture struct {
	target                    string
	writes, duplicates, stops int
	listLatency               time.Duration
	noTraffic, shortBurst     bool
	alertFault                string
}

func (s *simulatedFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	if req.Method == "POST" {
		s.writes++
	}
	body := "{}"
	switch {
	case path == "/v1/target":
		body = s.target
	case strings.HasSuffix(path, "/monitor-alert-evidence"):
		body = s.alertEvidence(req)
	case strings.HasSuffix(path, "/start"):
	case strings.HasSuffix(path, "/stop"):
		s.stops++
		body = `{"chat":1440,"large-log":1,"duplicate-alert":100,"slow-model":1,"abort-stream":1,"replace-worker":1,"storage-pressure":1}`
		if s.shortBurst {
			body = strings.Replace(body, "100", "99", 1)
		}
	case strings.HasSuffix(path, "/get"):
		if path == "/v1/on/get" {
			time.Sleep(11 * time.Millisecond)
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	case strings.HasSuffix(path, "/list"):
		if path == "/v1/on/list" {
			time.Sleep(s.listLatency)
		} else {
			time.Sleep(20 * time.Millisecond)
		}
	case strings.Contains(path, "/inject/"):
		if path == "/v1/on/inject/duplicate-alert/100" {
			s.duplicates++
		}
	case strings.Contains(path, "/sample/"):
		seq := path[strings.LastIndex(path, "/")+1:]
		body = fmt.Sprintf(sampleJSON, seq)
		if strings.HasPrefix(path, "/v1/on/") && !s.noTraffic {
			body = strings.Replace(body, `"provider_calls":0`, `"provider_calls":1`, 1)
			body = strings.Replace(body, `"worker_memory_bytes":0`, `"worker_memory_bytes":42`, 1)
		}
	default:
		return nil, fmt.Errorf("unexpected request %s", path)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

const sampleJSON = `{"sequence":%s,"age_seconds":1,"queue":20,"retained_bytes":200,"oom_kills":0,"duplicate_writes":0,"db_connections":2,"disk_bytes_per_second":0,"backend_millicpu":5,"backend_memory_bytes":7,"db_millicpu":5,"db_memory_bytes":8,"worker_millicpu":0,"worker_memory_bytes":0,"provider_calls":0}`

func TestAILoadRequiresCompletedWorkload(t *testing.T) {
	for _, short := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			cfg, s := synthetic()
			s.shortBurst, s.noTraffic = short, !short
			r, err := cfg.run(&http.Client{Transport: s})
			if err == nil || r.Passed || s.stops == 0 {
				t.Fatalf("incomplete workload was accepted or left running, short burst %t", short)
			}
		})
	}
}

func synthetic() (config, *simulatedFixture) {
	rev := strings.Repeat("a", 40)
	digest := "sha256:" + strings.Repeat("b", 64)
	body := fmt.Sprintf(`{"context":"scratch","disposable":true,"synthetic":true,"profile":"homelab-arm64-3x8gb","revision":"%s","cluster":"%s","images":["%s"],"requests":"%s","caps":"%s","dataset":"%s","trace":"%s","workload":"v2-monitor-alert-15s","quota_bytes":200}`, rev, digest, digest, digest, digest, digest, digest)
	return config{Context: "scratch", Allowlist: "other,scratch", Fixture: "http://127.0.0.1:8080", Pin: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body))), Revision: rev}, &simulatedFixture{target: body, listLatency: 22 * time.Millisecond}
}

func TestAILoadMatchedPair(t *testing.T) {
	for _, tooSlow := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			cfg, s := synthetic()
			if tooSlow {
				s.listLatency++
			}
			r, err := cfg.run(&http.Client{Transport: s})
			if (err != nil) != tooSlow {
				t.Fatalf("list latency %s: %v", s.listLatency, err)
			}
			if s.stops != 2 || s.duplicates != 1 || r.Off.Samples != 5760 || r.On.Samples != 5760 || r.GetRatio != 1.10 || (r.ListRatio > 1.10) != tooSlow || r.On.List.P95NS != s.listLatency.Nanoseconds() {
				t.Fatalf("wrong evidence: %+v", r)
			}
		})
	}
}

func TestAILoadRefusesUnapprovedTarget(t *testing.T) {
	for _, change := range []func(*config, *simulatedFixture){
		func(c *config, s *simulatedFixture) { c.Allowlist = "other,scratch2" },
		func(c *config, s *simulatedFixture) { c.Allowlist = "*" },
		func(c *config, s *simulatedFixture) { c.Fixture = "http://127.0.0.1:8080@other" },
		func(c *config, s *simulatedFixture) { c.Revision = strings.Repeat("b", 40) },
		func(c *config, s *simulatedFixture) { s.target += " " },
		func(c *config, s *simulatedFixture) {
			s.target = strings.ReplaceAll(s.target, "true", "false")
			c.Pin = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s.target)))
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			c, s := synthetic()
			change(&c, s)
			if _, err := c.run(&http.Client{Transport: s}); err == nil || s.writes > 0 {
				t.Fatal("unapproved trial attempted")
			}
		})
	}
}

func TestAILoadInvalidEvidence(t *testing.T) {
	for field, value := range map[string]any{"queue": 21, "retained_bytes": 201, "duplicate_writes": 1, "oom_kills": 1, "backend_millicpu": nil, "db_connections": -1, "sequence": 2, "age_seconds": 61, "worker_memory_bytes": "missing"} {
		var m map[string]any
		json.Unmarshal([]byte(fmt.Sprintf(sampleJSON, "1")), &m)
		m[field] = value
		b, _ := json.Marshal(m)
		var trial trial
		if err := trial.observe(b, 200); err == nil {
			t.Errorf("accepted invalid %s", field)
		}
	}
	for _, count := range []int{0, 999, 5760} {
		var op operation
		for range count {
			op.record(time.Millisecond, true)
		}
		if (op.valid()) != (count == 5760) {
			t.Errorf("unexpected verdict for %d", count)
		}
	}
	var zero operation
	for range 5760 {
		zero.record(0, true)
	}
	if zero.valid() {
		t.Fatal("accepted zero baseline")
	}
}
func TestAlertBurstNeedsObservedDedupEvidence(t *testing.T) {
	for _, fault := range []string{"old-adapter", "stale", "short", "cross-event", "replayed-delivery", "unrelated-job", "two-jobs", "off-job", "unobserved", "unexpected-response", "different-phases"} {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, s := synthetic()
				s.alertFault = fault
				r, err := cfg.run(&http.Client{Transport: s})
				if err == nil || r.Passed || s.stops == 0 {
					t.Fatal("accepted incomplete or mismatched real trigger evidence")
				}
			})
		})
	}
}

func (s *simulatedFixture) alertEvidence(req *http.Request) string {
	phase := strings.Split(req.URL.Path, "/")[2]
	trial := req.Header.Get("X-Trial-ID")
	hash := func(input string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(input))) }
	cohort := hash(trial + "monitor/event")
	job := ""
	jobs := []durableJob{}
	if phase == "on" {
		if s.alertFault == "different-phases" {
			cohort = hash("another monitor revision")
		}
		job = hash("admitted job")
		jobs = append(jobs, durableJob{Cohort: cohort, Job: job})
	}
	outcome := "disabled"
	if phase == "on" {
		outcome = "admitted"
	}
	receipts := make([]deliveryReceipt, 100)
	for i := range receipts {
		receipts[i] = deliveryReceipt{Delivery: hash(fmt.Sprint(phase, i)), Cohort: cohort, Outcome: outcome, Job: &job}
	}
	switch s.alertFault {
	case "unobserved":
		receipts[0].Job = nil
	case "unexpected-response":
		receipts[0].Outcome = "timeout"
	case "old-adapter":
		return "{}"
	case "stale":
		trial = "previous run"
	case "short":
		receipts = receipts[:99]
	case "cross-event":
		receipts[1].Cohort = hash("other event")
	case "replayed-delivery":
		receipts[1] = receipts[0]
	case "unrelated-job":
		if phase == "on" {
			jobs[0].Job = hash("other job")
		}
	case "two-jobs":
		if phase == "on" {
			jobs = append(jobs, durableJob{cohort, hash("duplicate job")})
		}
	case "off-job":
		if phase == "off" {
			jobs = append(jobs, durableJob{cohort, hash("baseline job")})
		}
	}
	raw, _ := json.Marshal(map[string]any{"trial": trial, "phase": phase, "cohort": cohort, "deliveries": receipts, "jobs": jobs})
	return string(raw)
}
