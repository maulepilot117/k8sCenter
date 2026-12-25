// Command ai-load runs two fixed 24-hour trials against a trusted local
// disposable-cluster adapter. See README.md for the versioned fixture contract.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	period  = 15 * time.Second
	slots   = int(24 * time.Hour / period)
	profile = "homelab-arm64-3x8gb"
)

type config struct {
	Context, Allowlist, Fixture, Pin, Revision string
	trialID                                    string
}

type manifest struct {
	Context, Profile, Revision, Cluster, Requests, Caps, Dataset, Trace, Workload string
	Images                                                                        []string
	Disposable, Synthetic                                                         bool
	Quota                                                                         int64 `json:"quota_bytes"`
}

var digest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var gateFailure = errors.New("acceptance failed")

func (c config) approved() bool {
	return regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`).MatchString(c.Context) &&
		slices.Contains(strings.Split(c.Allowlist, ","), c.Context) &&
		regexp.MustCompile(`^http://127\.0\.0\.1:[1-9][0-9]{0,4}$`).MatchString(c.Fixture) &&
		regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(c.Revision) && digest.MatchString(c.Pin)
}

func (c config) verify(raw []byte) (manifest, error) {
	var m manifest
	if fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != c.Pin || json.Unmarshal(raw, &m) != nil ||
		m.Context != c.Context || m.Revision != c.Revision || !m.Disposable || !m.Synthetic ||
		m.Profile != profile || m.Workload != "v2-monitor-alert-15s" || m.Quota <= 0 || len(m.Images) == 0 {
		return m, errors.New("missing or mismatched disposable target")
	}
	for _, d := range append([]string{m.Cluster, m.Requests, m.Caps, m.Dataset, m.Trace}, m.Images...) {
		if !digest.MatchString(d) {
			return m, errors.New("invalid fixture digest")
		}
	}
	return m, nil
}

// Never return fixture text, response headers, request URLs or transport errors.
func (c config) request(client *http.Client, method, path string) ([]byte, error) {
	req, err := http.NewRequest(method, c.Fixture+"/v1/"+path, nil)
	if err != nil {
		return nil, errors.New("invalid adapter address")
	}
	req.Header.Set("X-Test-Context", c.Context)
	req.Header.Set("X-Trial-ID", c.trialID)
	req.Header.Set("X-Target-Pin", c.Pin)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s unavailable", path)
	}
	defer resp.Body.Close()
	const limit = 64 << 10
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(b) > limit || resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s failed", path)
	}
	return b, nil
}

type operation struct {
	Count     int     `json:"count"`
	Errors    int     `json:"errors"`
	ErrorRate float64 `json:"error_rate"`
	P95NS     int64   `json:"p95_ns"`
	timings   []time.Duration
}

func (o *operation) record(d time.Duration, ok bool) {
	o.Count++
	if !ok || d <= 0 {
		o.Errors++
	} else {
		o.timings = append(o.timings, d)
	}
	o.ErrorRate = float64(o.Errors) / float64(o.Count)
}

func (o *operation) valid() bool {
	n := len(o.timings)
	if n < 1000 || n != slots || o.Errors != 0 {
		return false
	}
	slices.Sort(o.timings)
	o.P95NS = o.timings[(95*n-1)/100].Nanoseconds()
	return o.P95NS > 0
}

type trial struct {
	Started       time.Time        `json:"started"`
	Seconds       int64            `json:"seconds"`
	List          operation        `json:"list"`
	Get           operation        `json:"get"`
	Samples       int              `json:"samples"`
	Peaks         map[string]int64 `json:"peaks"`
	Workload      map[string]int   `json:"workload"`
	MonitorAlerts *alertSummary    `json:"monitor_alerts,omitempty"`
}

type alertSummary struct {
	VerifiedDeliveries int `json:"verified_deliveries"`
	DistinctJobs       int `json:"distinct_jobs"`
	cohort             string
}

type deliveryReceipt struct {
	Delivery string  `json:"delivery"`
	Cohort   string  `json:"cohort"`
	Outcome  string  `json:"outcome"`
	Job      *string `json:"job"`
}

type durableJob struct {
	Cohort string `json:"cohort"`
	Job    string `json:"job"`
}

// Compare HTTP delivery receipts with the adapter's independent durable run
// observations. Only the verified counts leave the process.
func (c config) alertEvidence(raw []byte, phase string) (*alertSummary, error) {
	var evidence struct {
		Trial      string            `json:"trial"`
		Phase      string            `json:"phase"`
		Cohort     string            `json:"cohort"`
		Deliveries []deliveryReceipt `json:"deliveries"`
		Jobs       []durableJob      `json:"jobs"`
	}
	if json.Unmarshal(raw, &evidence) != nil || evidence.Trial != c.trialID || evidence.Phase != phase ||
		!digest.MatchString(evidence.Cohort) || len(evidence.Deliveries) != 100 || evidence.Jobs == nil {
		return nil, errors.New("incomplete monitor alert evidence")
	}
	job := ""
	outcome := "disabled"
	switch phase {
	case "on":
		if len(evidence.Jobs) != 1 || evidence.Jobs[0].Cohort != evidence.Cohort || !digest.MatchString(evidence.Jobs[0].Job) {
			return nil, fmt.Errorf("%w: monitor burst did not produce one matching job", gateFailure)
		}
		job = evidence.Jobs[0].Job
		outcome = "admitted"
	case "off":
		if len(evidence.Jobs) != 0 {
			return nil, fmt.Errorf("%w: baseline monitor activity", gateFailure)
		}
	default:
		return nil, errors.New("unknown phase")
	}
	seen := make(map[string]bool)
	for _, receipt := range evidence.Deliveries {
		if !digest.MatchString(receipt.Delivery) || seen[receipt.Delivery] || receipt.Cohort != evidence.Cohort {
			return nil, errors.New("missing or mismatched monitor delivery receipt")
		}
		if receipt.Outcome != outcome || receipt.Job == nil || *receipt.Job != job {
			return nil, fmt.Errorf("%w: monitor delivery job mismatch", gateFailure)
		}
		seen[receipt.Delivery] = true
	}
	return &alertSummary{VerifiedDeliveries: len(seen), DistinctJobs: len(evidence.Jobs), cohort: evidence.Cohort}, nil
}

var metrics = []string{
	"sequence", "age_seconds", "queue", "retained_bytes", "oom_kills", "duplicate_writes",
	"db_connections", "disk_bytes_per_second", "backend_millicpu", "backend_memory_bytes",
	"db_millicpu", "db_memory_bytes", "worker_millicpu", "worker_memory_bytes", "provider_calls",
}

func (t *trial) observe(raw []byte, quota int64) error {
	var sample map[string]*int64
	if json.Unmarshal(raw, &sample) != nil || len(sample) != len(metrics) {
		return errors.New("incomplete telemetry")
	}
	if t.Peaks == nil {
		t.Peaks = make(map[string]int64)
	}
	for _, k := range metrics {
		if sample[k] == nil || *sample[k] < 0 {
			return fmt.Errorf("missing or invalid %s", k)
		}
		t.Peaks[k] = max(t.Peaks[k], *sample[k])
	}
	if *sample["sequence"] != int64(t.Samples+1) || *sample["age_seconds"] > 60 {
		return errors.New("stale or out-of-order telemetry")
	}
	t.Samples++
	if t.Peaks["queue"] > 20 || t.Peaks["retained_bytes"] > quota || t.Peaks["oom_kills"] != 0 || t.Peaks["duplicate_writes"] != 0 {
		return fmt.Errorf("%w: resource or write safety gate", gateFailure)
	}
	return nil
}

// Spread the faults across the trial and leave time for recovery.
var faults = map[int]string{
	240: "large-log", 960: "duplicate-alert", 1680: "slow-model",
	2400: "abort-stream", 3120: "replace-worker", 3840: "storage-pressure",
}

func (c config) runLoadTrial(client *http.Client, phase string, t *trial, quota int64) (err error) {
	post := func(path string) ([]byte, error) { return c.request(client, "POST", phase+"/"+path) }
	sent := map[string]int{}
	// Stop is idempotent even if the start acknowledgment timed out. Only
	// retain the known workload keys when the adapter confirms completion.
	defer func() {
		b, stopErr := post("stop")
		var done map[string]int
		if stopErr != nil || json.Unmarshal(b, &done) != nil || !maps.Equal(done, sent) {
			err = errors.Join(err, errors.New("stop or workload verification failed"))
		} else {
			t.Workload = sent
		}
	}()
	if _, err = post("start"); err != nil {
		return err
	}
	start := time.Now()
	t.Started = start.UTC()
	for i := range slots {
		if time.Since(start) >= time.Duration(i+1)*period {
			return errors.New("missed workload interval")
		}
		scenario := faults[i]
		if i%4 == 1 {
			scenario = "chat"
		}
		if scenario != "" {
			count := 1
			if scenario == "duplicate-alert" {
				count = 100
			}
			if _, err = post("inject/" + scenario + "/" + strconv.Itoa(count)); err != nil {
				return err
			}
			sent[scenario] += count
		}
		read := func(name string, op *operation) {
			before := time.Now()
			_, readErr := c.request(client, "GET", phase+"/"+name)
			op.record(time.Since(before), readErr == nil)
		}
		read("list", &t.List)
		read("get", &t.Get)
		if t.List.Errors+t.Get.Errors != 0 {
			return fmt.Errorf("%w: ordinary read failed", gateFailure)
		}
		next := start.Add(time.Duration(i+1) * period)
		if time.Now().After(next) {
			return errors.New("workload overran interval")
		}
		time.Sleep(time.Until(next))
		b, e := c.request(client, "GET", phase+"/sample/"+strconv.Itoa(i+1))
		if e != nil {
			return e
		}
		if err = t.observe(b, quota); err != nil {
			return err
		}
		if phase == "off" && (t.Peaks["provider_calls"] > 0 || t.Peaks["worker_memory_bytes"] > 0 || t.Peaks["worker_millicpu"] > 0) {
			return fmt.Errorf("%w: AI activity during baseline", gateFailure)
		}
	}
	t.Seconds = int64(time.Since(start) / time.Second)
	if t.Seconds < 86400 || t.Samples != slots || !t.Get.valid() || !t.List.valid() {
		return errors.New("incomplete trial")
	}
	if t.Peaks["backend_memory_bytes"] == 0 || t.Peaks["db_memory_bytes"] == 0 ||
		(phase == "on" && (t.Peaks["provider_calls"] == 0 || t.Peaks["worker_memory_bytes"] == 0)) {
		return errors.New("missing service or provider activity")
	}
	raw, err := c.request(client, "GET", phase+"/monitor-alert-evidence")
	if err != nil {
		return err
	}
	t.MonitorAlerts, err = c.alertEvidence(raw, phase)
	return err
}

type report struct {
	Version   int     `json:"version"`
	Revision  string  `json:"revision"`
	Profile   string  `json:"profile"`
	Pin       string  `json:"pin"`
	Quota     int64   `json:"quota_bytes"`
	Off       trial   `json:"off"`
	On        trial   `json:"on"`
	ListRatio float64 `json:"list_p95_ratio"`
	GetRatio  float64 `json:"get_p95_ratio"`
	Passed    bool    `json:"passed"`
	Status    string  `json:"status"`
	Missing   string  `json:"blocker,omitempty"`
}

func (c config) run(client *http.Client) (report, error) {
	r := report{Version: 1, Profile: profile, Status: "inconclusive"}
	if !c.approved() {
		return r, errors.New("explicit allowlisted loopback fixture, pin and revision required")
	}
	r.Revision, r.Pin = c.Revision, c.Pin
	c.trialID = rand.Text()
	for _, phase := range []string{"off", "on"} {
		b, err := c.request(client, "GET", "target")
		if err != nil {
			return r, err
		}
		m, err := c.verify(b)
		if err != nil {
			return r, err
		}
		r.Quota = m.Quota
		t := &r.Off
		if phase == "on" {
			t = &r.On
		}
		if err = c.runLoadTrial(client, phase, t, m.Quota); err != nil {
			if errors.Is(err, gateFailure) {
				r.Status = "failed"
			}
			return r, fmt.Errorf("%s: %w", phase, err)
		}
	}
	if r.Off.MonitorAlerts.cohort != r.On.MonitorAlerts.cohort {
		return r, errors.New("monitor alert workload identity changed between phases")
	}
	r.GetRatio = float64(r.On.Get.P95NS) / float64(r.Off.Get.P95NS)
	r.ListRatio = float64(r.On.List.P95NS) / float64(r.Off.List.P95NS)
	if r.GetRatio > 1.10 || r.ListRatio > 1.10 {
		r.Status = "failed"
		return r, errors.New("ordinary p95 regression exceeded 10%")
	}
	r.Passed = true
	r.Status = "passed"
	return r, nil
}

func main() {
	var c config
	flag.StringVar(&c.Context, "context", "", "disposable context")
	flag.StringVar(&c.Allowlist, "allowlist", "", "comma-separated approved test contexts")
	flag.StringVar(&c.Fixture, "fixture", "", "loopback fixture origin")
	flag.StringVar(&c.Pin, "pin", "", "approved target manifest sha256 digest")
	flag.StringVar(&c.Revision, "revision", "", "full revision")
	flag.Parse()
	client := &http.Client{
		Transport:     &http.Transport{MaxResponseHeaderBytes: 16 << 10},
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	r, err := c.run(client)
	if err != nil {
		r.Missing = err.Error()
	}
	if json.NewEncoder(os.Stdout).Encode(r) != nil || err != nil {
		os.Exit(1)
	}
}
