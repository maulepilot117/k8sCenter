package resources

import (
	"bufio"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func fragmentFixtures() map[string]string {
	long := strings.Repeat("界", 174762)
	return map[string]string{
		"short":    strings.Repeat("short\r\n", 500),
		"16KiB":    strings.Repeat("a", 16<<10) + "\n",
		"32KiB":    strings.Repeat("b", 32<<10) + "\n",
		"512KiB":   long + "\r\n",
		"limit":    strings.Repeat("x", (1<<20)-1) + "\n",
		"overflow": "first\n" + strings.Repeat("x", 1<<20) + "\n",
		"mixed":    long + "\nsmall\n" + strings.Repeat("a", 8191) + "\r\n" + long + "tail\r",
		"reuse":    long + "\n" + strings.Repeat("b", 32<<10) + "\n" + strings.Repeat("c", 120<<10) + "\r\n",
	}
}

func TestLogFragmentParity(t *testing.T) {
	for name, input := range fragmentFixtures() {
		scanner := bufio.NewScanner(strings.NewReader(input))
		scanner.Buffer(nil, 1<<20)
		var want []string
		for scanner.Scan() {
			want = append(want, scanner.Text())
		}
		got, truncated := readLogTail(t.Context(), iotest.HalfReader(strings.NewReader(input)))
		if truncated != (scanner.Err() != nil) || !slices.Equal(got, want) {
			t.Errorf("%s differs from ScanLines", name)
		}
	}
}

func BenchmarkLogFragments(b *testing.B) {
	for name, input := range fragmentFixtures() {
		b.Run(name, func(b *testing.B) {
			ctx := b.Context()
			for b.Loop() {
				readLogTail(ctx, strings.NewReader(input))
			}
		})
	}
}
