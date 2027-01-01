//go:build chartprofile

package helm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"runtime"
	"runtime/metrics"
	"slices"
	"sync"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/chart/loader/archive"
	c2load "helm.sh/helm/v4/pkg/chart/v2/loader"
)

func profileChartPackage(t *testing.T, size int, random bool) []byte {
	t.Helper()
	data := make([]byte, size)
	if random {
		rand.New(rand.NewSource(42)).Read(data)
	}
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	tw := tar.NewWriter(z)
	for _, file := range []struct {
		name string
		body []byte
	}{
		{"nginx/Chart.yaml", []byte("apiVersion: v2\nname: nginx\nversion: 1.3.0\n")},
		{"nginx/data.bin", data},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Size: int64(len(file.body)), Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(file.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Run with go test -tags chartprofile -v -run '^TestChartStageProfile$' -count=1 ./internal/helm.
// Trace each real HTTP/1.1 connection checkout and return. The interval
// before the package checkout includes admission and request preparation.
// OCI metadata, including the manifest transfer, precedes this interval.
// Post-transfer time includes expansion, loading and digest verification.
// Measure hashing and expansion separately in a separate pass, never subtract percentiles.
func TestChartStageProfile(t *testing.T) {
	allowLoopback(t)
	type fixture struct {
		name, ref, digest string
		body              []byte
	}
	var jobs []fixture
	for _, shape := range []struct {
		name   string
		size   int
		random bool
	}{
		{"small", 4096, true}, {"packed", 512 << 10, true}, {"expanded", 2 << 20, false},
	} {
		body := profileChartPackage(t, shape.size, shape.random)
		d := sha256Digest(body)
		reg := &fakeRegistry{manifests: map[string][]byte{"1.3.0": helmManifest(d, int64(len(body)))}, blobs: map[string][]byte{d: body}}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(body) }))
		t.Cleanup(srv.Close)
		jobs = append(jobs, fixture{"http/" + shape.name, srv.URL, d, body}, fixture{"oci/" + shape.name, "oci://" + reg.start(t) + "/charts/nginx", d, body})
	}

	if !chartWork.TryAcquire(2 * chartWorkBytes) {
		t.Fatal("expected both slots")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	_, _, err := FetchChart(ctx, jobs[0].ref, "nginx", "1.3.0", nil)
	cancel()
	chartWork.Release(2 * chartWorkBytes)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("blocked fetch did not honor timeout")
	}

	type reading struct{ wait, transfer, load, total time.Duration }
	results := make([]reading, 768)
	sample := func() uint64 {
		s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		metrics.Read(s)
		return s[0].Value.Uint64()
	}
	runtime.GC()
	base := sample()
	stop := make(chan struct{})
	peak := base
	var sampler sync.WaitGroup
	sampler.Go(func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				peak = max(peak, sample())
			}
		}
	})
	// Fixed mixed bursts avoid a goroutine per package in the whole run.
	for start := 0; start < len(results); start += 12 {
		var wg sync.WaitGroup
		for offset := range 12 {
			i := start + (offset+start/12)%12
			wg.Go(func() {
				j := jobs[i%len(jobs)]
				var mu sync.Mutex
				var gets, puts []time.Time
				trace := &httptrace.ClientTrace{
					GetConn: func(string) { mu.Lock(); defer mu.Unlock(); gets = append(gets, time.Now()) },
					PutIdleConn: func(err error) {
						if err == nil {
							mu.Lock()
							defer mu.Unlock()
							puts = append(puts, time.Now())
						}
					},
				}
				ctx := httptrace.WithClientTrace(t.Context(), trace)
				begin := time.Now()
				c, d, err := FetchChart(ctx, j.ref, "nginx", "1.3.0", nil)
				end := time.Now()
				if err != nil || c == nil || "sha256:"+d != j.digest {
					t.Errorf("%s invalid package %v", j.name, err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				last := i % 2
				if len(gets) != last+1 || len(puts) != last+1 {
					t.Errorf("%s incomplete trace %d/%d", j.name, len(gets), len(puts))
					return
				}
				from := begin
				if last > 0 {
					from = puts[last-1]
				}
				if from.After(gets[last]) || gets[last].After(puts[last]) || puts[last].After(end) {
					t.Error("unordered connection trace")
					return
				}
				results[i] = reading{gets[last].Sub(from), puts[last].Sub(gets[last]), end.Sub(puts[last]), end.Sub(begin)}
			})
		}
		wg.Wait()
		if t.Failed() {
			break
		}
	}
	close(stop)
	sampler.Wait()
	if t.Failed() {
		return
	}
	p95 := func(a []time.Duration) time.Duration {
		slices.Sort(a)
		return a[(95*len(a)-1)/100].Round(time.Microsecond)
	}
	for index, j := range jobs {
		var wait, transfer, load, total, hash, expand []time.Duration
		for i := index; i < len(results); i += len(jobs) {
			r := results[i]
			wait = append(wait, r.wait)
			transfer = append(transfer, r.transfer)
			load = append(load, r.load)
			total = append(total, r.total)
			start := time.Now()
			if sha256Digest(j.body) != j.digest {
				t.Fatal("digest mismatch")
			}
			hash = append(hash, time.Since(start))
			budget := archive.NewBudgetedReader(maxChartDecompressed, archive.MaxChartTarEntryCount)
			start = time.Now()
			files, err := archive.LoadArchiveFilesWithBudget(bytes.NewReader(j.body), budget)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c2load.LoadFilesWithBudget(files, budget); err != nil {
				t.Fatal(err)
			}
			expand = append(expand, time.Since(start))
		}
		t.Logf("%s n=%d bytes=%d p95 admission=%v transfer=%v load=%v standalone_hash=%v standalone_expand=%v total=%v", j.name, len(wait), len(j.body), p95(wait), p95(transfer), p95(load), p95(hash), p95(expand), p95(total))
	}
	t.Logf("heap_start=%d peak=%d growth=%d", base, peak, peak-base)
}
