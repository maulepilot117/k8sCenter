package helm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/rogpeppe/go-internal/diff"
	sigsyaml "sigs.k8s.io/yaml"

	k8syaml "github.com/kubecenter/kubecenter/internal/yaml"
)

// maxDiffBytes caps a unified diff so a huge manifest cannot fill a response.
const maxDiffBytes = 1 << 20

// maxDiffLines caps the lines compared: the diff indexes every one of them.
const maxDiffLines = 400_000

// maxMaskedBytes is where maskSecrets stops: a placeholder is longer than most
// values it replaces. unifiedDiff refuses anything longer, so a cut manifest
// is never compared as if it were whole.
const maxMaskedBytes = 16 << 20

// maxMaskedValues caps the Secret values masked in one document: writing the
// document out again takes about a kilobyte for each.
const maxMaskedValues = 20_000

// maskSecrets returns manifest with every Secret's data and stringData value
// replaced by a placeholder carrying a short digest of the original, so a
// diff shows that a value changed without showing it. Other documents pass
// through as written; a document that cannot be parsed or is over a limit is
// replaced outright, since it could hold a Secret.
func maskSecrets(manifest string) string {
	rd := k8syaml.NewDocumentReader([]byte(manifest))
	var out strings.Builder
	growth := maxMaskedBytes
	for n := 1; ; n++ {
		doc, err := rd.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// The rest was not read, so the digest covers the whole manifest.
			fmt.Fprintf(&out, "---\n%s", refused(n, []byte(manifest)))
			break
		}
		out.WriteString("---\n")
		out.WriteString(maskDocument(n, doc, &growth))
		if out.Len() > maxMaskedBytes {
			break
		}
	}
	return out.String()
}

// refused stands in for document n. The digest of content makes a change to it
// show up in a diff.
func refused(n int, content []byte) string {
	sum := sha256.Sum256(content)
	return fmt.Sprintf("# document %d could not be shown (sha256:%s)\n", n, hex.EncodeToString(sum[:4]))
}

func maskDocument(n int, doc []byte, growth *int) string {
	bad := refused(n, doc)
	if k8syaml.CheckUnsafeTags(doc) != nil || k8syaml.CheckDocument(doc, growth) != nil {
		return bad
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(doc, &obj); err != nil {
		return bad
	}
	switch n := maskTree(obj); {
	case n == 0:
		return string(doc)
	case n > maxMaskedValues:
		return bad
	}
	b, err := sigsyaml.Marshal(obj)
	if err != nil {
		return bad
	}
	return string(b)
}

// maskTree masks the data and stringData of every Secret under v, at any
// depth (a List or SecretList wraps them in items), and returns how many
// Secrets and values it found.
func maskTree(v any) (found int) {
	switch t := v.(type) {
	case map[string]any:
		if t["kind"] == "Secret" {
			found++
			for _, key := range []string{"data", "stringData"} {
				switch d := t[key].(type) {
				case nil:
				case map[string]any:
					for k, val := range d {
						d[k] = maskValue(val)
						found++
					}
				default:
					t[key] = maskValue(d)
				}
			}
		}
		if items, ok := t["items"].([]any); ok && t["kind"] == "SecretList" {
			for _, item := range items {
				// Kubernetes takes the kind of an item without one from the list.
				if m, ok := item.(map[string]any); ok && (m["kind"] == nil || m["kind"] == "") {
					m["kind"] = "Secret"
				}
			}
		}
		for _, c := range t {
			found += maskTree(c)
		}
	case []any:
		for _, c := range t {
			found += maskTree(c)
		}
	}
	return found
}

func maskValue(v any) string {
	raw, ok := v.(string)
	if !ok {
		b, _ := json.Marshal(v)
		raw = string(b)
	}
	sum := sha256.Sum256([]byte(raw))
	return "(masked, sha256:" + hex.EncodeToString(sum[:4]) + ")"
}

// unifiedDiff renders the difference between two manifests with 3 lines of
// context. Input past maxMaskedBytes or maxDiffLines is not compared, and
// output past maxDiffBytes is cut at a line boundary; truncated reports both.
func unifiedDiff(from, to, fromName, toName string) (out string, truncated bool) {
	if max(len(from), len(to)) > maxMaskedBytes || strings.Count(from, "\n")+strings.Count(to, "\n") > maxDiffLines {
		return "# too large to compare\n", true
	}
	// Anchored on unique lines, so a planted manifest cannot make it quadratic.
	d := string(diff.Diff(fromName, []byte(from), toName, []byte(to)))
	_, d, _ = strings.Cut(d, "\n") // the "diff from to" line
	return cutLines(d, maxDiffBytes)
}

// cutLines cuts s to at most n bytes at a line boundary, reporting whether
// it cut anything.
func cutLines(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	s = s[:n]
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[:i+1]
	}
	return s, true
}
