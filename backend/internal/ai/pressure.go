package ai

import (
	"context"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PressureStatus is safe for Operations. ProcessCPU is the backend's share
// of host CPU capacity. Process IO counters are cumulative since startup.
type PressureStatus struct {
	LastWorkerAt            time.Time `json:"lastWorkerAt"`
	LastInteractiveWorkerAt time.Time `json:"lastInteractiveWorkerAt,omitzero"`
	ObservedAt              time.Time `json:"observedAt,omitzero"`
	Stale                   bool      `json:"stale"`
	Unavailable             bool      `json:"unavailable"`
	KubernetesPressure      bool      `json:"kubernetesPressure"`
	Paused                  bool      `json:"paused"`
	Recovering              bool      `json:"recovering"`
	CPUBusy                 float64   `json:"cpuBusy"`
	MemoryAvailable         float64   `json:"memoryAvailable"`
	IOWait                  float64   `json:"ioWait"`
	DBP95Ms                 float64   `json:"dbP95Ms"`
	ProcessCPU              float64   `json:"processCPU"`
	ProcessRSSBytes         uint64    `json:"processRSSBytes"`
	ProcessReadBytes        uint64    `json:"processReadBytes"`
	ProcessWriteBytes       uint64    `json:"processWriteBytes"`
}

type pressureNodes interface {
	List(context.Context, metav1.ListOptions) (*corev1.NodeList, error)
}

type PressureObserver struct {
	scheduler  *Scheduler
	ping       func(context.Context) error
	nodes      pressureNodes
	proc       fs.FS
	previous   cpuCounters
	previousAt time.Time
	latency    [20]dbProbe
	next       int
}

type dbProbe struct {
	at       time.Time
	duration time.Duration
}

// NewPressureObserver uses the backend's existing, installation-local clients.
// Missing procfs, partial node data and failed probes suspend background work.
func NewPressureObserver(s *Scheduler, ping func(context.Context) error, nodes pressureNodes) *PressureObserver {
	return &PressureObserver{scheduler: s, ping: ping, nodes: nodes, proc: os.DirFS("/proc")}
}

// Run uses one serial loop with no queued requests or overlapping probes.
// The default 15s interval gives five DB probes per sample and 20 per minute.
func (o *PressureObserver) Run(ctx context.Context) {
	const probesPerSample = 5
	interval := o.scheduler.policy.SampleInterval / probesPerSample
	if interval <= 0 || o.ping == nil || o.nodes == nil {
		o.scheduler.Observe(PressureSample{Unavailable: true})
		return
	}
	o.previousAt = time.Now()
	o.previous, _ = readCPU(o.proc, &PressureSample{})
	o.scheduler.Observe(PressureSample{Unavailable: true, ObservedAt: o.previousAt})
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			// Space actual starts at least one interval apart even after
			// scheduling delays. Never replay a backlog of missed ticks.
			at := time.Now()
			timer.Reset(interval)
			o.poll(ctx, at, i%probesPerSample == 0)
		}
	}
}

func (o *PressureObserver) poll(ctx context.Context, at time.Time, sampleDue bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := o.ping(ctx); err != nil || ctx.Err() != nil {
		o.scheduler.Observe(PressureSample{ObservedAt: at, Unavailable: true})
		return
	}
	o.latency[o.next] = dbProbe{at, time.Since(start)}
	o.next = (o.next + 1) % len(o.latency)
	if !sampleDue {
		return
	}
	p := PressureSample{ObservedAt: at, DBP95: o.dbP95(at)}
	cpu, ok := readCPU(o.proc, &p)
	p.Unavailable = !ok || at.Sub(o.previousAt) > o.scheduler.policy.MaxAge || !cpu.delta(o.previous, &p)
	o.previous, o.previousAt = cpu, at
	p.KubernetesPressure, ok = o.nodePressure(ctx)
	p.Unavailable = p.Unavailable || !ok || ctx.Err() != nil
	o.scheduler.Observe(p)
}

// Nearest-rank p95 over recent successful probes, including pool wait time.
func (o *PressureObserver) dbP95(at time.Time) time.Duration {
	var samples [20]time.Duration
	n := 0
	for _, probe := range o.latency {
		if !probe.at.IsZero() && at.Sub(probe.at) <= o.scheduler.policy.MaxAge {
			samples[n] = probe.duration
			n++
		}
	}
	// poll always inserts a successful probe at this timestamp first.
	slices.Sort(samples[:n])
	return samples[(95*n-1)/100]
}

func (o *PressureObserver) nodePressure(ctx context.Context) (pressured, complete bool) {
	// Always read current API state. A list requiring more pages is not
	// evidence that every node is healthy.
	const limit = 128
	list, err := o.nodes.List(ctx, metav1.ListOptions{Limit: limit})
	if err != nil || list == nil || len(list.Items) == 0 || len(list.Items) > limit || list.Continue != "" {
		return false, false
	}
	complete = true
	for i := range list.Items {
		var ready, memory, disk, pid bool
		for _, c := range list.Items[i].Status.Conditions {
			switch c.Type {
			case corev1.NodeReady:
				ready = c.Status == corev1.ConditionTrue
				continue
			case corev1.NodeMemoryPressure:
				memory = c.Status == corev1.ConditionFalse
			case corev1.NodeDiskPressure:
				disk = c.Status == corev1.ConditionFalse
			case corev1.NodePIDPressure:
				pid = c.Status == corev1.ConditionFalse
			default:
				continue
			}
			if c.Status == corev1.ConditionTrue {
				return true, true
			}
		}
		complete = complete && ready && memory && disk && pid
	}
	return pressured, complete
}

type cpuCounters struct {
	total, idle, wait, process uint64
}

func (c cpuCounters) delta(prev cpuCounters, p *PressureSample) bool {
	if prev.total == 0 || c.total <= prev.total || c.idle < prev.idle || c.wait < prev.wait || c.process < prev.process {
		return false
	}
	total, idle, wait := c.total-prev.total, c.idle-prev.idle, c.wait-prev.wait
	if idle > total || wait > total-idle {
		return false
	}
	p.CPUBusy = 100 * float64(total-idle-wait) / float64(total)
	p.IOWait = 100 * float64(wait) / float64(total)
	p.ProcessCPU = 100 * float64(c.process-prev.process) / float64(total)
	return true
}

// Only a bounded prefix is needed, including just the aggregate line of stat.
func procText(proc fs.FS, path string) string {
	f, err := proc.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 16<<10))
	if err != nil {
		return ""
	}
	return string(b)
}

func procValue(data, key string) (uint64, bool) {
	for line := range strings.SplitSeq(data, "\n") {
		if rest, ok := strings.CutPrefix(line, key+":"); ok {
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				n, err := strconv.ParseUint(fields[0], 10, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}

func readCPU(proc fs.FS, p *PressureSample) (cpuCounters, bool) {
	var c cpuCounters
	first, _, _ := strings.Cut(procText(proc, "stat"), "\n")
	fields := strings.Fields(first)
	if len(fields) < 9 || fields[0] != "cpu" {
		return c, false
	}
	// user through steal. Linux already accounts for guest in user/nice.
	for i, raw := range fields[1:9] {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return cpuCounters{}, false
		}
		c.total += n
		switch i {
		case 3:
			c.idle = n
		case 4:
			c.wait = n
		}
	}
	// The parenthesized command may itself contain spaces and ')'.
	stat := procText(proc, "self/stat")
	end := strings.LastIndexByte(stat, ')')
	fields = strings.Fields(stat[end+1:])
	if end < 0 || len(fields) < 22 {
		return cpuCounters{}, false
	}
	user, errUser := strconv.ParseUint(fields[11], 10, 64)
	system, errSystem := strconv.ParseUint(fields[12], 10, 64)
	rss, errRSS := strconv.ParseUint(fields[21], 10, 64)
	if errUser != nil || errSystem != nil || errRSS != nil {
		return cpuCounters{}, false
	}
	c.process = user + system
	p.ProcessRSSBytes = rss * uint64(os.Getpagesize())

	mem := procText(proc, "meminfo")
	total, totalOK := procValue(mem, "MemTotal")
	available, availableOK := procValue(mem, "MemAvailable")
	if !totalOK || !availableOK || total == 0 || available > total {
		return cpuCounters{}, false
	}
	p.MemoryAvailable = 100 * float64(available) / float64(total)
	counters := procText(proc, "self/io")
	var readOK, writeOK bool
	p.ProcessReadBytes, readOK = procValue(counters, "read_bytes")
	p.ProcessWriteBytes, writeOK = procValue(counters, "write_bytes")
	return c, readOK && writeOK
}
