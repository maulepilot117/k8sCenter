package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type pressureNodeList struct {
	list  *corev1.NodeList
	err   error
	calls atomic.Int32
}

func (n *pressureNodeList) List(ctx context.Context, options metav1.ListOptions) (*corev1.NodeList, error) {
	n.calls.Add(1)
	if _, ok := ctx.Deadline(); !ok || options.Limit != 128 {
		return nil, errors.New("unbounded node request")
	}
	return n.list, n.err
}

func healthyNodes() *pressureNodeList {
	node := corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
		{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
		{Type: corev1.NodePIDPressure, Status: corev1.ConditionFalse},
	}}}
	return &pressureNodeList{list: &corev1.NodeList{Items: []corev1.Node{node}}}
}

func pressureProc(step int) fstest.MapFS {
	// Per 100 ticks: 30 busy, 60 idle, 10 waiting. Guest time is included
	// in user time. The host process accounts for 5 ticks.
	stat := fmt.Sprintf("cpu %d 0 0 %d %d 0 0 0 7 0\n", step*30, step*60, step*10)
	self := fmt.Sprintf("1 (test ) app) R 0 0 0 0 0 0 0 0 0 0 %d 1 0 0 0 0 0 0 0 0 10\n", step*5)
	return fstest.MapFS{
		"stat":      {Data: []byte(stat)},
		"meminfo":   {Data: []byte("MemTotal: 500 kB\nMemAvailable: 100 kB\n")},
		"self/stat": {Data: []byte(self)},
		"self/io":   {Data: []byte("read_bytes: 123\nwrite_bytes: 456\n")},
	}
}

// Advance the fixture from the synctest clock without replacing the
// observer's filesystem while its sampling loop is running.
type timedPressureProc struct{ start time.Time }

func (p timedPressureProc) Open(name string) (fs.File, error) {
	step := int(time.Since(p.start)/(15*time.Second)) + 1
	return pressureProc(step).Open(name)
}

func testPressureObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
		if got := s.Pressure(); !got.Stale || !got.Unavailable || !got.Paused || !got.LastWorkerAt.IsZero() {
			t.Fatalf("initial status %+v", got)
		}
		nodes := healthyNodes()
		var pings atomic.Int32
		observer := NewPressureObserver(s, func(ctx context.Context) error {
			pings.Add(1)
			time.Sleep(10 * time.Millisecond)
			return ctx.Err()
		}, nodes)
		observer.proc = timedPressureProc{start: time.Now()}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go observer.Run(ctx)
		synctest.Wait()
		for i := 1; i <= 5; i++ {
			time.Sleep(15*time.Second + 10*time.Millisecond)
			synctest.Wait()
			status := s.Pressure()
			if status.Stale || status.Unavailable || status.KubernetesPressure || !status.Paused ||
				status.Recovering != (i == 5) || status.CPUBusy != 30 || status.IOWait != 10 ||
				status.MemoryAvailable != 20 || status.DBP95Ms != 10 || status.ProcessCPU != 5 ||
				status.ProcessRSSBytes != uint64(10*os.Getpagesize()) || status.ProcessReadBytes != 123 ||
				status.ProcessWriteBytes != 456 || int(pings.Load()) != i*5 || int(nodes.calls.Load()) != i {
				t.Fatalf("sample %d: %+v, %d pings, %d node lists", i, status, pings.Load(), nodes.calls.Load())
			}
			if i < 5 {
				wantClaim(t, s, "background", "")
			}
		}
		wantClaim(t, s, "background", "background")
		wantClaim(t, s, "background", "")
		if !s.Pressure().LastWorkerAt.Equal(time.Now()) {
			t.Fatal("missing worker poll time")
		}
		cancel()
		synctest.Wait()
		time.Sleep(time.Minute)
		if status := s.Pressure(); !status.Stale || !status.Paused || status.Recovering || pings.Load() != 25 || nodes.calls.Load() != 5 {
			t.Fatalf("stopped observer: %+v, %d pings, %d node lists", status, pings.Load(), nodes.calls.Load())
		}
		wantClaim(t, s, "shared", "interactive")
	})
}

func testPressureFailures(t *testing.T) {
	for name, fail := range map[string]func(*PressureObserver, *pressureNodeList){
		"DB timeout": func(o *PressureObserver, _ *pressureNodeList) {
			o.ping = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
		},
		"node API":     func(_ *PressureObserver, n *pressureNodeList) { n.err = errors.New("private cluster detail") },
		"partial list": func(_ *PressureObserver, n *pressureNodeList) { n.list.Continue = "next" },
		"no nodes":     func(_ *PressureObserver, n *pressureNodeList) { n.list.Items = nil },
		"missing condition": func(_ *PressureObserver, n *pressureNodeList) {
			n.list.Items[0].Status.Conditions = n.list.Items[0].Status.Conditions[:3]
		},
		"unknown condition": func(_ *PressureObserver, n *pressureNodeList) {
			n.list.Items[0].Status.Conditions[1].Status = corev1.ConditionUnknown
		},
		"counter reset":      func(o *PressureObserver, _ *pressureNodeList) { o.proc = pressureProc(0) },
		"stale CPU baseline": func(o *PressureObserver, _ *pressureNodeList) { o.previousAt = time.Now().Add(-2 * time.Minute) },
		"missing IO":         func(o *PressureObserver, _ *pressureNodeList) { delete(o.proc.(fstest.MapFS), "self/io") },
		"missing memory":     func(o *PressureObserver, _ *pressureNodeList) { delete(o.proc.(fstest.MapFS), "meminfo") },
		"invalid stat":       func(o *PressureObserver, _ *pressureNodeList) { delete(o.proc.(fstest.MapFS), "self/stat") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
				s.Observe(healthyPressure())
				nodes := healthyNodes()
				o := NewPressureObserver(s, func(context.Context) error { return nil }, nodes)
				o.proc = pressureProc(2)
				o.previous, _ = readCPU(pressureProc(1), &PressureSample{})
				o.previousAt = time.Now().Add(-15 * time.Second)
				fail(o, nodes)
				start := time.Now()
				o.poll(t.Context(), start, true)
				if got := s.Pressure(); !got.Paused || !got.Unavailable || time.Since(start) > 2*time.Second {
					t.Fatalf("failure status %+v", got)
				}
				wantClaim(t, s, "shared", "interactive")
			})
		})
	}
	for i := 1; i <= 3; i++ {
		n := healthyNodes()
		n.list.Items[0].Status.Conditions[i].Status = corev1.ConditionTrue
		s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
		s.Observe(healthyPressure())
		o := NewPressureObserver(s, func(context.Context) error { return nil }, n)
		o.proc = pressureProc(2)
		o.previous, _ = readCPU(pressureProc(1), &PressureSample{})
		o.previousAt = time.Now().Add(-15 * time.Second)
		o.poll(t.Context(), time.Now(), true)
		if got := s.Pressure(); !got.Paused || !got.KubernetesPressure || got.Unavailable {
			t.Fatalf("condition %d: %+v", i, got)
		}
	}
	s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
	s.Observe(PressureSample{ObservedAt: time.Now(), ProcessCPU: math.NaN()})
	if _, err := json.Marshal(s.Pressure()); err != nil || !s.Pressure().Unavailable {
		t.Fatalf("invalid metrics leaked into Operations: %v", err)
	}
}

func testPressureDBWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
		d := time.Duration(0)
		o := NewPressureObserver(s, func(context.Context) error { time.Sleep(d); return nil }, healthyNodes())
		for i := 1; i <= 20; i++ {
			d = time.Duration(i) * time.Millisecond
			o.poll(t.Context(), time.Now(), false)
		}
		if got := o.dbP95(time.Now()); got != 19*time.Millisecond {
			t.Fatalf("p95 %v", got)
		}
		time.Sleep(time.Minute)
		d = time.Millisecond
		o.poll(t.Context(), time.Now(), false)
		if got := o.dbP95(time.Now()); got != d {
			t.Fatalf("expired samples affected p95: %v", got)
		}
	})
}
