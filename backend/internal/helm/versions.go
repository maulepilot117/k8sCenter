package helm

import "github.com/Masterminds/semver/v3"

// Latest picks the newest of available that is above deployed. Prereleases
// count only when deployed is itself one. Versions keep the form given in
// available. ok is false when deployed is not a semantic version.
func Latest(deployed string, available []string) (latest string, newer bool, ok bool) {
	cur, err := semver.NewVersion(deployed)
	if err != nil {
		return "", false, false
	}
	best, bestV := deployed, cur
	for _, a := range available {
		v, err := semver.NewVersion(a)
		if err != nil || (v.Prerelease() != "" && cur.Prerelease() == "") {
			continue
		}
		if v.GreaterThan(bestV) {
			best, bestV = a, v
		}
	}
	return best, bestV.GreaterThan(cur), true
}

// sameVersion reports whether a and b name one version: equal as semantic
// versions when both parse ("v1.3.0" and "1.3.0"), else equal once a
// leading "v" is dropped, as Artifact Hub drops it.
func sameVersion(a, b string) bool {
	va, errA := semver.NewVersion(a)
	vb, errB := semver.NewVersion(b)
	if errA == nil && errB == nil {
		return va.Equal(vb)
	}
	return ahVersion(a) == ahVersion(b)
}
