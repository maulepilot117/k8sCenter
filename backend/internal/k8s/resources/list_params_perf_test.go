package resources

import (
	"net/http/httptest"
	"testing"
)

func BenchmarkP4ListQuery(b *testing.B) {
	for _, tc := range []struct{ name, query string }{
		{"empty", ""},
		{"selectors", "limit=250&labelSelector=app%3Ddb%2Ctier%21%3Dcanary&continue=cursor%2B1"},
		{"malformed", "limit=bad&continue=next&labelSelector=%zz"},
		{"duplicate", "limit=600&limit=2&labelSelector=a&labelSelector=b&continue=x&continue=y"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequest("GET", "/pods?"+tc.query, nil)
			b.ReportAllocs()
			for b.Loop() {
				parseListParams(req)
			}
		})
	}
}

func TestP4ListQuery(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  ListParams
	}{
		{"", ListParams{Limit: 100}},
		{"limit=-1", ListParams{Limit: 100}},
		{"limit=250&labelSelector=app%3Ddb%2Ctier%21%3Dcanary&continue=cursor%2B1", ListParams{Limit: 250, LabelSelector: "app=db,tier!=canary", Continue: "cursor+1"}},
		{"limit=bad&continue=next&labelSelector=%zz", ListParams{Limit: 100, Continue: "next"}},
		{"limit=600&limit=2&labelSelector=a&labelSelector=b&continue=x&continue=y", ListParams{Limit: 500, LabelSelector: "a", Continue: "x"}},
	} {
		if got := parseListParams(httptest.NewRequest("GET", "/pods?"+tc.query, nil)); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.query, got, tc.want)
		}
	}
}
