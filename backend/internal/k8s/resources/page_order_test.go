package resources

import (
	"fmt"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPageJoinedOrdering(t *testing.T) {
	for _, n := range []int{1, 500, 799, 800, 801, 2048, 20000, 100000} {
		var input []any
		for _, i := range rand.New(rand.NewSource(15)).Perm(n) {
			ns := []string{"", "a", "a-1", "a0", "a/b", "a.b", fmt.Sprintf("team-%d", i)}[i%7]
			name := []string{"a", "a/x", "x", "/x", "", "z", fmt.Sprint(i)}[i%7]
			if n >= 20000 {
				name += strconv.Itoa(i)
			}
			input = append(input, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}})
		}
		before := slices.Clone(input)
		want := slices.Clone(input)
		slices.SortFunc(want, func(a, b any) int { return strings.Compare(objectKey(a), objectKey(b)) })
		for _, token := range []string{"", "bad", "-2", "1", "99", "250", strconv.Itoa(n - 100), strconv.Itoa(n - 1), strconv.Itoa(n)} {
			start, _ := strconv.Atoi(token)
			start = max(0, min(start, n))
			end := min(n, start+100)
			next := ""
			if end < n {
				next = strconv.Itoa(end)
			}
			got, cursor := paginateAny(input, 100, token)
			if !slices.Equal(got, want[start:end]) || cursor != next || !slices.Equal(input, before) {
				t.Fatalf("n=%d token=%q page, token or input changed", n, token)
			}
		}
	}
}

func BenchmarkPageKeyShapes(b *testing.B) {
	for _, n := range []int{500, 20000, 100000} {
		for _, namespaces := range []int{0, 51, n} {
			items := make([]any, n)
			for i, k := range rand.New(rand.NewSource(1)).Perm(n) {
				ns := ""
				if namespaces > 0 {
					ns = fmt.Sprintf("team-%d", k%namespaces)
				}
				items[i] = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("pod-%05d", k)}}
			}
			b.Run(fmt.Sprintf("rows=%d/namespaces=%d", n, namespaces), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					paginateAny(items, 100, "")
				}
			})
		}
	}
}
