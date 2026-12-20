package helm

import "testing"

func TestLatest(t *testing.T) {
	cases := []struct {
		name, deployed string
		avail          []string
		latest         string
		newer, ok      bool
	}{
		{"stable skips rc", "1.2.0", []string{"1.2.0", "1.3.0", "1.4.0-rc.1"}, "1.3.0", true, true},
		{"v prefix kept", "v1.2.0", []string{"v1.10.0"}, "v1.10.0", true, true},
		{"prerelease follows prerelease", "1.4.0-rc.1", []string{"1.4.0-rc.2"}, "1.4.0-rc.2", true, true},
		{"nothing newer", "1.2.0", []string{"1.1.0"}, "1.2.0", false, true},
		{"unparseable deployed", "latest", []string{"1.0.0"}, "", false, false},
		{"garbage ignored", "1.2.0", []string{"garbage"}, "1.2.0", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l, n, ok := Latest(c.deployed, c.avail)
			if l != c.latest || n != c.newer || ok != c.ok {
				t.Fatalf("got %q %v %v", l, n, ok)
			}
		})
	}
}
