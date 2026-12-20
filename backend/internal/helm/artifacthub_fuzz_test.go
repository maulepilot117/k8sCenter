package helm

import (
	"slices"
	"strings"
	"testing"
)

var fuzzAHPkg = fxPkg{
	repo: "cert-manager", name: "cert-manager", home: "https://cert-manager.io",
	source: "https://github.com/cert-manager/cert-manager", maintainer: "cert-manager-maintainers",
	logo: "6d75ecff", verified: true, versions: []string{"1.22.0", "1.14.0"},
}

// checkAHPackage: a parsed package must carry a ref that round-trips into a
// request path, since Match and later manual links build URLs from it.
func checkAHPackage(t *testing.T, p *AHPackage) {
	t.Helper()
	if p.Ref != p.Repo.Name+"/"+p.Name {
		t.Fatalf("ref %q does not match repo %q and name %q", p.Ref, p.Repo.Name, p.Name)
	}
	// Checked by hand, not through refPath, so a loosened validRefPart fails here.
	if p.Name == "" || p.Repo.Name == "" || strings.Count(p.Ref, "/") != 1 || strings.ContainsAny(p.Ref, "?#") {
		t.Fatalf("parsed ref %q is not requestable", p.Ref)
	}
	if slices.Contains(p.Links, "") || slices.Contains(p.Maintainers, "") || slices.Contains(p.Versions, "") {
		t.Fatalf("empty entry kept: %+v", p)
	}
}

// FuzzParseSearch: search bodies come from the network. Oracles: no panic;
// only exact-name packages with requestable refs are returned; never more
// than the response held.
func FuzzParseSearch(f *testing.F) {
	f.Add([]byte(`{"packages":[`+fuzzAHPkg.searchItem()+`]}`), "cert-manager")
	f.Add([]byte(`{"packages":[{"name":"a/b","repository":{"name":"r"}}]}`), "a/b")
	f.Add([]byte(`{"packages":[{"name":"x","repository":null}]}`), "x")
	f.Add([]byte(`{"packages":[{"name":"x","repository":{"name":""}}]}`), "x")
	f.Add([]byte(`{"packages":"nope"}`), "")
	f.Add([]byte(`[`), "x")
	f.Fuzz(func(t *testing.T, body []byte, chart string) {
		pkgs, n, err := parseSearch(body, chart)
		if err != nil {
			return
		}
		if len(pkgs) > n {
			t.Fatalf("%d packages from a response of %d", len(pkgs), n)
		}
		for i := range pkgs {
			if pkgs[i].Name != chart {
				t.Fatalf("package %q returned for chart %q", pkgs[i].Name, chart)
			}
			checkAHPackage(t, &pkgs[i])
		}
	})
}

// FuzzParsePackage: package bodies come from the network. Oracles: no
// panic; a parsed package always has a requestable ref and no empty entries.
func FuzzParsePackage(f *testing.F) {
	f.Add([]byte(fuzzAHPkg.versionBody("1.14.0")))
	f.Add([]byte(`{"name":"x","repository":{"name":"r?q"}}`))
	f.Add([]byte(`{"name":"x","repository":{"name":"r"},"links":[{"url":""}],"maintainers":[{}],"available_versions":[{"version":""}]}`))
	f.Add([]byte(`{"name":"","repository":{"name":"r"}}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{`))
	f.Fuzz(func(t *testing.T, body []byte) {
		p, err := parsePackage(body)
		if err != nil {
			return
		}
		checkAHPackage(t, p)
	})
}
