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
		// Review Focus 2.
		{"calendar version", "2024.01.15", []string{"2023.12.31", "2024.02.01"}, "2024.02.01", true, true},
		{"stable skips a newer rc", "1.2.2", []string{"1.2.3-rc.1"}, "1.2.2", false, true},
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

func TestAnnounced(t *testing.T) {
	for _, c := range []struct {
		latest, last string
		want         bool
	}{
		{"1.3.0", "", false},
		{"1.3.0", "1.3.0", true},
		{"1.3.0", "v1.3.0", true},
		{"1.2.5", "1.3.0", true}, // older than announced: not news
		{"1.3.1", "1.3.0", false},
		{"nightly", "nightly", true},
		{"nightly", "1.3.0", false},
	} {
		if got := announced(c.latest, c.last); got != c.want {
			t.Errorf("announced(%q, %q) = %v, want %v", c.latest, c.last, got, c.want)
		}
	}
}
