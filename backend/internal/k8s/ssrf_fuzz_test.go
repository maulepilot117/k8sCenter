package k8s

import (
	"context"
	"net"
	"testing"
)

// FuzzCheckIPNotPrivate fuzzes the pure SSRF IP-classification core.
// Oracle: every address classified as loopback, private (RFC1918),
// link-local (incl. 169.254.169.254 cloud metadata), unspecified, or
// CGNAT (RFC6598 100.64.0.0/10) MUST be rejected. A regression that
// lets any of these through is an SSRF hole. CGNAT is not covered by
// any net.IP stdlib predicate, so the oracle reuses the same
// package-internal cgnatNet as production — without this, removing the
// cgnatNet guard from checkIPNotPrivate would be invisible to the fuzzer.
func FuzzCheckIPNotPrivate(f *testing.F) {
	// 4-byte (IPv4) and 16-byte (IPv6) seeds spanning each blocked class.
	f.Add([]byte{127, 0, 0, 1})       // loopback
	f.Add([]byte{10, 0, 0, 1})        // private
	f.Add([]byte{192, 168, 1, 1})     // private
	f.Add([]byte{169, 254, 169, 254}) // link-local / metadata (teeth)
	f.Add([]byte{100, 64, 0, 1})      // CGNAT (teeth — no stdlib predicate covers this)
	f.Add([]byte{0, 0, 0, 0})         // unspecified
	f.Add([]byte{8, 8, 8, 8})         // public (should pass)
	f.Add(make([]byte, 16))           // IPv6 unspecified
	f.Add([]byte{1, 2, 3})            // malformed length
	// NAT64 64:ff9b::a9fe:a9fe and 6to4 2002:a9fe:a9fe::1 both deliver to
	// 169.254.169.254 (teeth: no IPv6 predicate rejects them).
	f.Add([]byte{0, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0, 169, 254, 169, 254})
	f.Add([]byte{0x20, 0x02, 169, 254, 169, 254, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})

	f.Fuzz(func(t *testing.T, raw []byte) {
		// Only 4- and 16-byte slices form a valid net.IP; others yield
		// an unusable IP and are not a meaningful SSRF input.
		if len(raw) != 4 && len(raw) != 16 {
			return
		}
		ip := net.IP(raw)
		err := checkIPNotPrivate(ip)

		// Judge the address a NAT64 (64:ff9b::/96) or 6to4 (2002::/16)
		// relay delivers to, decoded here independently of production.
		if len(raw) == 16 && ip.To4() == nil {
			nat64 := [4]byte{0, 0x64, 0xff, 0x9b}
			if [4]byte(raw[:4]) == nat64 && [8]byte(raw[4:12]) == [8]byte{} {
				ip = net.IPv4(raw[12], raw[13], raw[14], raw[15])
			} else if raw[0] == 0x20 && raw[1] == 0x02 {
				ip = net.IPv4(raw[2], raw[3], raw[4], raw[5])
			}
		}
		mustReject := ip.IsLoopback() ||
			ip.IsPrivate() ||
			ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() ||
			ip.IsUnspecified() ||
			cgnatNet.Contains(ip)

		if mustReject && err == nil {
			t.Fatalf("SSRF hole: checkIPNotPrivate accepted blocked address %s", ip)
		}
	})
}

// FuzzValidateRemoteURLContext is crash-safety only. A pre-cancelled
// context guarantees the DNS path (LookupIPAddr) returns immediately
// without real network I/O, so the fuzzer exercises only URL parsing
// and the IP-literal branch. Oracle: never panics.
func FuzzValidateRemoteURLContext(f *testing.F) {
	f.Add("https://10.0.0.1:6443")
	f.Add("https://169.254.169.254:6443")
	f.Add("https://example.com")
	f.Add("not-a-url")
	f.Add("")
	f.Add("https://[::1]:6443")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel: hostname lookups fail fast, no real DNS

	f.Fuzz(func(t *testing.T, rawURL string) {
		_ = ValidateRemoteURLContext(ctx, rawURL) // must not panic
	})
}
