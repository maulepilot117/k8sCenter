package monitoring

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type budgetTransport func(*http.Request) (*http.Response, error)

func (f budgetTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func budgetResponse(body string, status int) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1}
}
func TestResponseBudgets(t *testing.T) {
	for _, body := range []string{`{"status":"success","data":{"resultType":"vector","result":[]}}` + strings.Repeat(" ", (16<<20)+1), `{"status":"success","data":{"resultType":"vector","result":[` + strings.Repeat(`{"metric":{},"value":[1,"2"]},`, 10000) + `{"metric":{},"value":[1,"2"]}]}}`} {
		rt := budgetTransport(func(*http.Request) (*http.Response, error) { return budgetResponse(body, 200), nil })
		p, err := NewPrometheusClientWithTransport("http://fixture", rt)
		if err != nil {
			t.Fatal(err)
		}
		if v, _, err := p.Query(t.Context(), "up", time.Now()); err == nil || v != nil {
			t.Fatal("expected explicit error without partial series")
		}
	}
}
func TestGrafanaBudget(t *testing.T) {
	for _, body := range []string{"[]x", "[]" + strings.Repeat(" ", (4<<20)+1)} {
		g := &GrafanaClient{baseURL: "http://fixture", httpClient: &http.Client{Transport: budgetTransport(func(*http.Request) (*http.Response, error) { return budgetResponse(body, 200), nil })}}
		if _, err := g.SearchDashboards(t.Context(), "a&b"); err == nil {
			t.Error("accepted invalid search")
		}
	}
	calls := 0
	g := &GrafanaClient{baseURL: "http://fixture", httpClient: &http.Client{Transport: budgetTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			return budgetResponse("private-token", 500), nil
		}
		calls++
		if r.URL.Query().Get("tag") != "a&b" || r.URL.Query().Get("page") != fmt.Sprint(calls) {
			t.Error("incorrect query scope")
		}
		if calls == 1 {
			return budgetResponse("["+strings.Repeat(`{"uid":"a"},`, 499)+`{"uid":"b"}]`, 200), nil
		}
		return budgetResponse(`[{"uid":"c"}]`, 200), nil
	})}}
	if err := g.CreateFolder(t.Context(), "a", "b"); err == nil || strings.Contains(err.Error(), "private-token") {
		t.Error("leaked diagnostic")
	}
	if v, err := g.SearchDashboards(t.Context(), "a&b"); err != nil || len(v) != 501 || calls != 2 {
		t.Error("incomplete search", len(v), err)
	}
}

func BenchmarkP2Upstreams(b *testing.B) {
	for _, kind := range []string{"GrafanaError", "PrometheusOverflow"} {
		b.Run(kind, func(b *testing.B) {
			body := strings.Repeat(" ", 20<<20)
			rt := budgetTransport(func(*http.Request) (*http.Response, error) { return budgetResponse(body, 500), nil })
			g := &GrafanaClient{baseURL: "http://fixture", httpClient: &http.Client{Transport: rt}}
			p, _ := NewPrometheusClientWithTransport("http://fixture", rt)
			for b.Loop() {
				if kind == "GrafanaError" {
					_ = g.CreateFolder(context.Background(), "id", "name")
				} else {
					_, _, _ = p.Query(b.Context(), "up", time.Time{})
				}
			}
		})
	}
}

func TestGrafanaEmptySearchIsArray(t *testing.T) {
	g := &GrafanaClient{baseURL: "http://fixture", httpClient: &http.Client{Transport: budgetTransport(func(*http.Request) (*http.Response, error) {
		return budgetResponse("[]", 200), nil
	})}}
	results, err := g.SearchDashboards(t.Context(), "none")
	if err != nil || results == nil || len(results) != 0 {
		t.Fatalf("empty array became %#v, error %v", results, err)
	}
}
