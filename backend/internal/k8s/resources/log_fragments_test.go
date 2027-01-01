package resources

import (
	"bufio"
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func fragmentFixtures() map[string]string {
	long := strings.Repeat("界", 174762)
	// A UTF-8 rune straddles the 64 KiB boundary, then reuse that
	// scratch for alternating short, medium and longer log records.
	boundary := strings.Repeat("界", (64<<10)/3)
	return map[string]string{
		"short":    strings.Repeat("short\r\n", 500),
		"dense":    strings.Repeat("one log message\n", 10000),
		"partial":  strings.Repeat("界\r\n\ninfo\n", 900) + "last\r",
		"64KiB":    boundary + "\n",
		"64KiB+1":  boundary + "\r\n",
		"uneven":   strings.Repeat("ok\n"+boundary+"界\r\n"+strings.Repeat("b", 9<<10)+"\n", 12) + "tail\r",
		"96KiB":    strings.Repeat("c", 96<<10) + "\n",
		"16KiB":    strings.Repeat("a", 16<<10) + "\n",
		"32KiB":    strings.Repeat("b", 32<<10) + "\n",
		"512KiB":   long + "\r\n",
		"limit":    strings.Repeat("x", (1<<20)-1) + "\n",
		"overflow": "first\n" + strings.Repeat("x", 1<<20) + "\n",
		"mixed":    long + "\nsmall\n" + strings.Repeat("a", 8191) + "\r\n" + long + "tail\r",
		"reuse":    long + "\n" + strings.Repeat("b", 32<<10) + "\n" + strings.Repeat("c", 120<<10) + "\r\n",
	}
}

type cancelLogRead struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelLogRead) Read(dst []byte) (int, error) {
	n, err := r.Reader.Read(dst)
	r.cancel()
	return n, err
}

func TestLogTailBufferedRecords(t *testing.T) {
	// Two reader fills, each ending in CRLF. Blank and one-byte
	// lines must survive a later refill and a terminal read failure.
	block := strings.Repeat("A\n\nlog\r\n", 1024)
	body := block + strings.ReplaceAll(block, "A", "B") + "partial\r"
	r := io.MultiReader(strings.NewReader(body), iotest.ErrReader(io.ErrUnexpectedEOF))
	got, cut := readLogTail(t.Context(), r)
	want := strings.Split(strings.ReplaceAll(body, "\r", ""), "\n")
	if !cut || !slices.Equal(got, want) {
		t.Fatal("buffered lines differ after refill or terminal read error")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got, cut = readLogTail(ctx, cancelLogRead{strings.NewReader(body), cancel})
	if !cut || got != nil {
		t.Fatal("cancellation during a buffered run exposed partial content")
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
