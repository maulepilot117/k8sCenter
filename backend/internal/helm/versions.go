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
