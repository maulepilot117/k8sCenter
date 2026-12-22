package yaml

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

	yamlv2 "go.yaml.in/yaml/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// --- Security Tests ---

func TestCheckSecurity_EmptyBody(t *testing.T) {
	err := CheckSecurity([]byte{})
	if err == nil {
		t.Fatal("expected error for empty body")
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCheckSecurity_TooLarge(t *testing.T) {
	data := make([]byte, MaxBodySize+1)
	for i := range data {
		data[i] = 'a'
	}
	err := CheckSecurity(data)
	if err == nil {
		t.Fatal("expected error for oversized body")
	}
	if !strings.Contains(err.Error(), "maximum size") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCheckSecurity_UnsafeTags(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{"python", "data: !!python/object:os.system 'ls'"},
		{"ruby", "data: !!ruby/object:Gem::Installer"},
		{"js", "data: !!js/function 'alert(1)'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckSecurity([]byte(tt.yaml))
			if err == nil {
				t.Fatal("expected error for unsafe tag")
			}
			if !strings.Contains(err.Error(), "unsafe YAML tag") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestCheckSecurity_AnchorsAliasesAllowed(t *testing.T) {
	// Anchors/aliases are allowed in pre-parse security checks.
	// YAML bomb protection is handled per document by CheckDocument.
	yaml := `
a: &anchor
  key: value
b: *anchor
`
	err := CheckSecurity([]byte(yaml))
	if err != nil {
		t.Fatalf("expected anchors/aliases to be allowed, got: %v", err)
	}
}

func TestCheckSecurity_URLsWithAmpersand(t *testing.T) {
	// Verify URLs with & are not rejected (was a false positive before)
	yaml := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
data:
  url: "https://example.com?foo&bar"
`
	err := CheckSecurity([]byte(yaml))
	if err != nil {
		t.Fatalf("expected URL with & to be allowed, got: %v", err)
	}
}

func TestCheckSecurity_ValidYAML(t *testing.T) {
	yaml := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
data:
  key: value
`
	err := CheckSecurity([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCheckSecurity_CommentsWithStarNotRejected(t *testing.T) {
	// Comments containing * should not be rejected
	yaml := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
# This is a comment with *star and &ampersand
data:
  key: value
`
	err := CheckSecurity([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error for comment with star: %v", err)
	}
}

const cmHead = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"

// Each body is small and would take hundreds of MiB to convert unchecked.
func TestParseMultiDoc_RefusesBombs(t *testing.T) {
	big := strings.Repeat("x", 100<<10)
	laughs := "data:\n  a0: &a0 [x,x,x,x,x,x,x,x,x,x]\n"
	for i := 1; i < 9; i++ {
		laughs += fmt.Sprintf("  a%d: &a%d [%s*a%d]\n", i, i, strings.Repeat(fmt.Sprintf("*a%d,", i-1), 9), i-1)
	}
	// Each anchor is as deep as the parser allows and holds the one before it.
	deep := cmHead
	for i := range 7 {
		inner := "x"
		if i > 0 {
			inner = fmt.Sprintf("*d%d", i-1)
		}
		deep += fmt.Sprintf("d%d: &d%d %s%s%s\n", i, i, strings.Repeat("[", 9900), inner, strings.Repeat("]", 9900))
	}
	doc := cmHead + "data: {a: &a " + big + ", b: [*a" + strings.Repeat(", *a", 30) + "]}\n---\n"
	for name, tc := range map[string]struct {
		body, want string
	}{
		"one long value":       {cmHead + "data: {a: &a " + big + ", b: [*a" + strings.Repeat(", *a", 2000) + "]}\n", "possible YAML bomb"},
		"long key":             {cmHead + "data: {a: &a " + big + ", b: [{*a : 1}" + strings.Repeat(", {*a : 1}", 2000) + "]}\n", "possible YAML bomb"},
		"long value in a key":  {cmHead + "a: &a " + big + "\n? [*a" + strings.Repeat(", *a", 2000) + "]\n: b\n", errComplexKey.Error()},
		"key in a merge":       {cmHead + "a: &a " + big + "\n<<: {? [*a" + strings.Repeat(", *a", 2000) + "] : b}\n", errComplexKey.Error()},
		"merged values":        {cmHead + "a: &a {k: " + big + "}\nb: [{<<: *a}" + strings.Repeat(", {<<: *a}", 2000) + "]\n", "possible YAML bomb"},
		"beside null keys":     {cmHead + "a: &a " + big + "\nb: {~ : [*a" + strings.Repeat(", *a", 2000) + "]}\n", "possible YAML bomb"},
		"null values":          {cmHead + "a: &a " + big + "\nb: [{*a : }" + strings.Repeat(", {*a : }", 2000) + "]\n", "possible YAML bomb"},
		"small aliased items":  {strings.Repeat(cmHead+"a: &a [{}"+strings.Repeat(",{}", 399)+"]\nb: [*a"+strings.Repeat(",*a", 99)+"]\n---\n", 20), "items"},
		"nested aliases":       {deep, errTooDeep.Error()},
		"nested alias maps":    {strings.NewReplacer("[", "{a: ", "]", "}").Replace(deep), errTooDeep.Error()},
		"dense UTF-16, LE":     {utf16Text(binary.LittleEndian, "k: [\u5d40,"+strings.Repeat("a,", MaxItems)+"]\n"), ErrTooManyItems.Error()},
		"dense UTF-16, BE":     {utf16Text(binary.BigEndian, "k: [\u405d,"+strings.Repeat("a,", MaxItems)+"]\n"), ErrTooManyItems.Error()},
		"itself":               {cmHead + "a: &a [*a]\n", errAliasLoop.Error()},
		"numbers, nested":      {cmHead + "a: &a 0." + strings.Repeat("0", 1<<20) + "\nb: &b [*a" + strings.Repeat(",*a", 99) + "]\nc: [*b" + strings.Repeat(",*b", 99) + "]\n", "possible YAML bomb"},
		"aliased empty items":  {cmHead + "a: &a [{}" + strings.Repeat(",{}", 399) + "]\nb: [*a" + strings.Repeat(",*a", 1099) + "]\n", "possible YAML bomb"},
		"billion laughs":       {cmHead + laughs, ""},
		"after a JSON object":  {"{}\n" + cmHead + "data: {a: &a " + big + ", b: [*a" + strings.Repeat(", *a", 2000) + "]}\n", ""},
		"split over documents": {strings.Repeat(doc, 20), "expands to more than"},
		"dense YAML":           {cmHead + "data: [0" + strings.Repeat(",0", MaxItems) + "]\n", ErrTooManyItems.Error()},
		"dense, NEL breaks":    {cmHead + "data:\n" + strings.Repeat("-\u0085", MaxItems+1), ErrTooManyItems.Error()},
		"dense, LS breaks":     {cmHead + "data:\n" + strings.Repeat("-\u2028", MaxItems+1), ErrTooManyItems.Error()},
		"dense, PS breaks":     {cmHead + "data:\n" + strings.Repeat("?\u2029", MaxItems+1), ErrTooManyItems.Error()},
		"dense JSON":           {`{"data":[0` + strings.Repeat(",0", MaxItems) + `]}`, ErrTooManyItems.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, err := ParseMultiDoc([]byte(tc.body))
			runtime.ReadMemStats(&after)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if err != nil && len(err.Error()) > 1<<10 {
				t.Errorf("the error itself has %d bytes", len(err.Error()))
			}
			if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 250 {
				t.Errorf("allocated %d MiB in all, want at most 250", got)
			}
		})
	}
}

func TestParseMultiDoc_Accepts(t *testing.T) {
	js := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"%s"},"data":{"a":"*&\ud83d\ude00"}}`
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"aliases":              {cmHead + "data: {a: &a v, b: *a}\n", 1},
		"JSON":                 {fmt.Sprintf(js, "a"), 1},
		"JSON stream":          {fmt.Sprintf(js, "a") + "\n" + fmt.Sprintf(js, "b"), 2},
		"JSON then YAML":       {fmt.Sprintf(js, "a") + "\n---\n" + cmHead, 2},
		"JSON, YAML, no ---":   {fmt.Sprintf(js, "a") + "\n" + cmHead, 2},
		"JSON, comment":        {fmt.Sprintf(js, "a") + "\n# c\n", 1},
		"end marker":           {cmHead + "...\n# c\n", 1},
		"commas after {}":      {cmHead + "spec: {}\ndata:\n  a: |\n" + strings.Repeat("    1,2,3,4,5,6,7,8\n", 30_000), 1},
		"commas after flow":    {cmHead + "spec: {\"a\":[1, 'b c'], d: {e: \"f,g\"}}\ndata:\n  a: |\n" + strings.Repeat("    1,2,3,4,5,6,7,8\n", 30_000), 1},
		"commas after JSON":    {cmHead + "data:\n  b: '{\"a\":\"b\",\"c\":[]}'\n  a: |\n" + strings.Repeat("    1,2,3,4,5,6,7,8\n", 30_000), 1},
		"commas after PromQL":  {cmHead + "data:\n  p: 'sum(rate(x{job=\"a\"}[5m]))'\n  a: |\n" + strings.Repeat("    1,2,3,4,5,6,7,8\n", 30_000), 1},
		"a list aliased often": {cmHead + "env: &e [" + strings.Repeat("{name: a, value: b},", 50) + "]\njobs:\n" + strings.Repeat("- env: *e\n", 1000), 1},
		"UTF-16":               {utf16Text(binary.BigEndian, cmHead+"data: {a: 'b,c'}\n"), 1},
		"nested below limit":   {cmHead + "a: &a " + strings.Repeat("[", 4000) + strings.Repeat("]", 4000) + "\nb: " + strings.Repeat("[", 4000) + "*a" + strings.Repeat("]", 4000) + "\n", 1},
		"flow-style YAML":      {"{apiVersion: v1, kind: ConfigMap, metadata: {name: x}}", 1},
		"empty documents":      {"---\n# c\n---\n" + cmHead + "---\n", 1},
		"at the item limit":    {cmHead + "data: [" + strings.Repeat("0,", MaxItems-6) + "0]\n", 1},
		"addresses in text":    {cmHead + "spec: {}\ndata:\n  a: |\n" + strings.Repeat("    2001:db8:1:2::/64\n", 45_000), 1},
		"commas in text":       {cmHead + "data:\n  a: \"" + strings.Repeat("a,", MaxItems+1) + "\"\n", 1},
		"commas in JSON text":  {`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x"},"data":{"a":"` + strings.Repeat("a,", MaxItems+1) + `"}}`, 1},
		"long value, no alias": {cmHead + "data: {a: '*&" + strings.Repeat("x", 1<<20) + "'}\n", 1},
	} {
		docs, err := ParseMultiDoc([]byte(tc.body))
		if err != nil || len(docs) != tc.want {
			t.Errorf("%s: %d documents, err %v; want %d", name, len(docs), err, tc.want)
		}
	}
}

// The converter reads one value of a document; the rest must not vanish.
func TestParseMultiDoc_RefusesWhatItWouldDrop(t *testing.T) {
	js := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"}}`
	for name, body := range map[string]string{
		"after an end marker":  cmHead + "...\n" + cmHead,
		"after flow style":     "{apiVersion: v1, kind: ConfigMap, metadata: {name: x}}\n" + js,
		"after dedented block": "  apiVersion: v1\n  kind: ConfigMap\n  metadata: {name: x}\ndata: {}\n",
		"stray bracket":        cmHead + "...\n]\n",
		"cut off JSON":         js + "\n" + `{"apiVersion":"v1",`,
	} {
		if docs, err := ParseMultiDoc([]byte(body)); err == nil {
			t.Errorf("%s: read %d documents without an error", name, len(docs))
		}
	}
}

// Typed Helm values reach the check without being split into documents.
func TestCheckDocument_OneDocumentOnly(t *testing.T) {
	if err := CheckDocument([]byte("a: 1\n---\nb: 2\n"), new(MaxAliasGrowth)); err != errTrailing {
		t.Errorf("two documents: err = %v", err)
	}
	for _, doc := range []string{"", "a: 1\n---\n", "---\na: 1\n...\n# c\n"} {
		if err := CheckDocument([]byte(doc), new(MaxAliasGrowth)); err != nil {
			t.Errorf("%q: %v", doc, err)
		}
	}
}

// A budget shared by many documents does not raise what one may take.
func TestCheckSize_Growth(t *testing.T) {
	doc := func(n int) []byte {
		return []byte("a: &a " + strings.Repeat("x", 1<<20) + "\nb: [" + strings.Repeat("*a,", n) + "]\n")
	}
	growth := 4 * MaxAliasGrowth
	if err := CheckSize(doc(5), &growth); err != ErrAliasExpansion {
		t.Errorf("5 MiB of growth: err = %v", err)
	}
	if err := CheckSize(doc(3), &growth); err != nil || growth > 4*MaxAliasGrowth-3<<20+100 || growth < 4*MaxAliasGrowth-3<<20-100 {
		t.Errorf("3 MiB of growth: err = %v, %d left", err, growth)
	}
}

// The reader must keep a last line without a newline, whatever its length, and
// must not add to a value that keeps its line breaks.
func TestParseMultiDoc_KeepsTheLastLine(t *testing.T) {
	for _, n := range []int{4095, 4096, 4097, 8192} {
		line := "  a: " + strings.Repeat("x", n-len("  a: "))
		for _, end := range []string{"", "\n"} {
			docs, err := ParseMultiDoc([]byte(cmHead + "data:\n" + line + end))
			if err != nil || len(docs) != 1 {
				t.Fatalf("%d bytes, end %q: %d documents, err %v", n, end, len(docs), err)
			}
			if v, _, _ := unstructured.NestedString(docs[0].Object, "data", "a"); len(v) != n-len("  a: ") {
				t.Errorf("%d bytes, end %q: value has %d bytes", n, end, len(v))
			}
		}
	}
	docs, err := ParseMultiDoc([]byte(cmHead + "data:\n  a: |+\n    x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedString(docs[0].Object, "data", "a"); v != "x\n" {
		t.Errorf("kept line breaks: %q, want one", v)
	}
}

// utf16Text encodes s as UTF-16 with a byte-order mark.
func utf16Text(order binary.AppendByteOrder, s string) string {
	b := order.AppendUint16(nil, 0xfeff)
	for _, u := range utf16.Encode([]rune(s)) {
		b = order.AppendUint16(b, u)
	}
	return string(b)
}

// builtNodes counts what the parser builds for doc, or returns false if doc is
// neither a map nor a list.
func builtNodes(doc []byte) (int, bool) {
	var m yamlv2.MapSlice // keeps repeated keys
	if yamlv2.Unmarshal(doc, &m) == nil {
		return nodes(m), true
	}
	var l []any
	if yamlv2.Unmarshal(doc, &l) == nil {
		return nodes(l), true
	}
	return 0, false
}

func nodes(v any) int {
	n := 1
	switch t := v.(type) {
	case []any:
		for _, e := range t {
			n += nodes(e)
		}
	case map[any]any: // a map inside a list
		for k, e := range t {
			n += nodes(k) + nodes(e)
		}
	case yamlv2.MapSlice:
		for _, e := range t {
			n += nodes(e.Key) + nodes(e.Value)
		}
	}
	return n
}

// The item count bounds memory only if no way of writing items escapes it:
// repeat random snippets and compare it with what the parser builds.
func TestYAMLItems_CoversWhatTheParserBuilds(t *testing.T) {
	chars := []string{"a", "b", "'c'", `"d"`, ":", ":", ",", ",", "-", "?", "[", "]", "{", "}", " ", " ", "\n", "\n  ", "\t", "\u0085", "\u2028", "\u2029", "|", "#", "!", "'", `"`, "é", "\ufeff"}
	rng := rand.New(rand.NewPCG(1, 2))
	parsed, lists := 0, 0
	for i := range 60_000 {
		snippet := ""
		for range 1 + rng.IntN(7) {
			snippet += chars[rng.IntN(len(chars))]
		}
		if i == 0 {
			snippet = "'a':1," // a map of its own for each, inside a list
		}
		body := strings.Repeat(snippet, 40)
		// Snippets before the dense part try to pass for a closed bracket.
		dense := strings.Repeat("a,", 100)
		for _, doc := range []string{"k:\n  " + body, "k: [" + body + "]", "k: {" + body + "}", "k: [" + snippet + dense + "]", "[" + snippet + "[" + dense + "]]"} {
			built, ok := builtNodes([]byte(doc))
			if !ok {
				continue
			}
			if built > 40 {
				parsed++
				if doc[0] == '[' {
					lists++
				}
			}
			if got := yamlItems([]byte(doc)); built > 2*got+3 {
				t.Fatalf("%q repeated builds %d nodes but counts %d items", snippet, built, got)
			}
		}
	}
	if parsed < 100 || lists < 100 {
		t.Errorf("only %d dense documents parsed, %d of them lists, too few to mean anything", parsed, lists)
	}
}

// --- Parser Tests ---

func TestParseMultiDoc_SingleDocument(t *testing.T) {
	yaml := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
data:
  key: value
`
	docs, err := ParseMultiDoc([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(docs) != 1 {
		t.Fatalf("expected 1 document, got %d", len(docs))
	}
	if docs[0].GetKind() != "ConfigMap" {
		t.Fatalf("expected kind ConfigMap, got %s", docs[0].GetKind())
	}
	if docs[0].GetName() != "test" {
		t.Fatalf("expected name test, got %s", docs[0].GetName())
	}
}

func TestParseMultiDoc_MultipleDocuments(t *testing.T) {
	yaml := `apiVersion: v1
kind: ConfigMap
metadata:
  name: cm1
---
apiVersion: v1
kind: Service
metadata:
  name: svc1
`
	docs, err := ParseMultiDoc([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("expected 2 documents, got %d", len(docs))
	}
	if docs[0].GetKind() != "ConfigMap" {
		t.Fatalf("expected first doc kind ConfigMap, got %s", docs[0].GetKind())
	}
	if docs[1].GetKind() != "Service" {
		t.Fatalf("expected second doc kind Service, got %s", docs[1].GetKind())
	}
}

func TestParseMultiDoc_SkipsEmptyDocuments(t *testing.T) {
	yaml := `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test
---
---
`
	docs, err := ParseMultiDoc([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(docs) != 1 {
		t.Fatalf("expected 1 document (empty docs skipped), got %d", len(docs))
	}
}

func TestParseMultiDoc_MissingAPIVersion(t *testing.T) {
	yaml := `kind: ConfigMap
metadata:
  name: test
`
	_, err := ParseMultiDoc([]byte(yaml))
	if err == nil {
		t.Fatal("expected error for missing apiVersion")
	}
	if !strings.Contains(err.Error(), "apiVersion") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseMultiDoc_MissingKind(t *testing.T) {
	yaml := `apiVersion: v1
metadata:
  name: test
`
	_, err := ParseMultiDoc([]byte(yaml))
	if err == nil {
		t.Fatal("expected error for missing kind")
	}
	if !strings.Contains(err.Error(), "kind") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseMultiDoc_MissingName(t *testing.T) {
	yaml := `apiVersion: v1
kind: ConfigMap
metadata:
  labels:
    app: test
`
	_, err := ParseMultiDoc([]byte(yaml))
	if err == nil {
		t.Fatal("expected error for missing metadata.name")
	}
	if !strings.Contains(err.Error(), "metadata.name") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseMultiDoc_GenerateNameAccepted(t *testing.T) {
	yaml := `apiVersion: v1
kind: Pod
metadata:
  generateName: test-
`
	docs, err := ParseMultiDoc([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(docs) != 1 {
		t.Fatalf("expected 1 document, got %d", len(docs))
	}
}

func TestParseMultiDoc_JSON(t *testing.T) {
	jsonDoc := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test"},"data":{"key":"value"}}`
	docs, err := ParseMultiDoc([]byte(jsonDoc))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(docs) != 1 {
		t.Fatalf("expected 1 document, got %d", len(docs))
	}
}

func TestParseMultiDoc_NoValidDocs(t *testing.T) {
	yaml := `---
---
`
	_, err := ParseMultiDoc([]byte(yaml))
	if err == nil {
		t.Fatal("expected error for no valid documents")
	}
	if !strings.Contains(err.Error(), "no valid") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// --- Export Tests ---

func TestCleanForExport_StripsServerFields(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":              "test",
				"namespace":         "default",
				"uid":               "abc-123",
				"resourceVersion":   "12345",
				"generation":        int64(1),
				"creationTimestamp": "2024-01-01T00:00:00Z",
				"managedFields":     []interface{}{},
				"ownerReferences":   []interface{}{},
				"selfLink":          "/api/v1/namespaces/default/configmaps/test",
			},
			"data": map[string]interface{}{
				"key": "value",
			},
			"status": map[string]interface{}{
				"phase": "Active",
			},
		},
	}

	clean := CleanForExport(obj)

	// Check stripped fields
	if _, exists, _ := unstructured.NestedString(clean.Object, "metadata", "uid"); exists {
		t.Error("uid should be stripped")
	}
	if _, exists, _ := unstructured.NestedString(clean.Object, "metadata", "resourceVersion"); exists {
		t.Error("resourceVersion should be stripped")
	}
	if _, exists, _ := unstructured.NestedFieldNoCopy(clean.Object, "metadata", "managedFields"); exists {
		t.Error("managedFields should be stripped")
	}
	if _, exists, _ := unstructured.NestedFieldNoCopy(clean.Object, "metadata", "ownerReferences"); exists {
		t.Error("ownerReferences should be stripped")
	}
	if _, exists, _ := unstructured.NestedFieldNoCopy(clean.Object, "status"); exists {
		t.Error("status should be stripped")
	}

	// Check preserved fields
	if clean.GetName() != "test" {
		t.Errorf("name should be preserved, got %s", clean.GetName())
	}
	if clean.GetNamespace() != "default" {
		t.Errorf("namespace should be preserved, got %s", clean.GetNamespace())
	}

	// Check original is not modified
	if obj.GetName() == "" {
		t.Error("original object should not be modified")
	}
	if _, exists, _ := unstructured.NestedString(obj.Object, "metadata", "uid"); !exists {
		t.Error("original uid should still exist")
	}
}

func TestCleanForExport_StripsNoisyAnnotations(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name": "test",
				"annotations": map[string]interface{}{
					"kubectl.kubernetes.io/last-applied-configuration": "{}",
					"deployment.kubernetes.io/revision":                "1",
					"app.kubernetes.io/name":                           "test",
				},
			},
		},
	}

	clean := CleanForExport(obj)
	annotations := clean.GetAnnotations()

	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("last-applied-configuration should be stripped")
	}
	if _, ok := annotations["deployment.kubernetes.io/revision"]; ok {
		t.Error("revision annotation should be stripped")
	}
	if annotations["app.kubernetes.io/name"] != "test" {
		t.Error("app.kubernetes.io/name should be preserved")
	}
}

func TestCleanForExport_EmptyAnnotationsRemoved(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name": "test",
				"annotations": map[string]interface{}{
					"kubectl.kubernetes.io/last-applied-configuration": "{}",
				},
			},
		},
	}

	clean := CleanForExport(obj)
	if _, exists, _ := unstructured.NestedFieldNoCopy(clean.Object, "metadata", "annotations"); exists {
		t.Error("empty annotations map should be removed entirely")
	}
}

func TestExportToYAML_ProducesValidYAML(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":            "test",
				"namespace":       "default",
				"uid":             "abc-123",
				"resourceVersion": "12345",
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}

	yamlBytes, err := ExportToYAML(obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	yamlStr := string(yamlBytes)
	if !strings.Contains(yamlStr, "apiVersion: v1") {
		t.Error("YAML should contain apiVersion")
	}
	if !strings.Contains(yamlStr, "kind: ConfigMap") {
		t.Error("YAML should contain kind")
	}
	if strings.Contains(yamlStr, "uid:") {
		t.Error("YAML should not contain uid")
	}
	if strings.Contains(yamlStr, "resourceVersion:") {
		t.Error("YAML should not contain resourceVersion")
	}
}

func TestUIDMatchesExpected(t *testing.T) {
	obj := &unstructured.Unstructured{}
	obj.SetUID("uid-live")
	cases := []struct {
		name     string
		expected string
		want     bool
	}{
		{"no expectation keeps the original behaviour", "", true},
		{"same object", "uid-live", true},
		{"same-name replacement is refused", "uid-old", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := uidMatchesExpected(obj, tc.expected); got != tc.want {
				t.Errorf("uidMatchesExpected(%q) = %t; want %t", tc.expected, got, tc.want)
			}
		})
	}
}
