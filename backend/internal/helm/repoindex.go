package helm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
)

// maxIndexNodes bounds YAML structural tokens, because yaml.v3 builds a node
// tree whose cost scales with node count, not bytes (a 4 MiB flow sequence
// of 2M items peaked at ~390 MiB).
const maxIndexNodes = 300_000

var errIndexUnsupported = errors.New("unsupported repository index format; link its Artifact Hub package instead")

const (
	maxIndexBytes  = 64 << 20 // streamed, so memory does not scale with it
	maxIndexRedirs = 3
	indexUserAgent = "k8sCenter"
)

var (
	errRedirectBlocked = errors.New("redirect blocked")
)

var indexTimeout = 30 * time.Second

var errIndexTooLarge = errors.New("repository index too large; link its Artifact Hub package instead")

// Swapped by tests so a loopback server is reachable; production never skips them.
var (
	validateURL = k8s.ValidateRemoteURLContext
	dialContext = k8s.SafeDialContext
)

// ValidateRepoURL checks the shape and the address of a user-typed repo URL.
func ValidateRepoURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid repository URL: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("repository URL must be http or https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return errors.New("repository URL must not carry credentials, a query or a fragment")
	}
	if err := validateURL(ctx, raw); err != nil {
		return fmt.Errorf("repository URL not allowed: %w", err)
	}
	return nil
}

// RepoVersions returns the versions of chart listed in <repoURL>/index.yaml.
func RepoVersions(ctx context.Context, repoURL, chart string) ([]string, error) {
	if err := ValidateRepoURL(ctx, repoURL); err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout:   indexTimeout,
		Transport: &http.Transport{DialContext: dialContext, Proxy: nil},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxIndexRedirs {
				return fmt.Errorf("%w: too many redirects", errRedirectBlocked)
			}
			if err := validateURL(req.Context(), req.URL.String()); err != nil {
				return fmt.Errorf("%w: %w", errRedirectBlocked, err)
			}
			return nil
		},
	}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(repoURL, "/")+"/index.yaml", nil)
	if err != nil {
		return nil, fmt.Errorf("building index request: %w", err)
	}
	req.Header.Set("User-Agent", indexUserAgent)
	res, err := client.Do(req)
	if err != nil {
		// The client's own Timeout also matches DeadlineExceeded, so only the
		// caller's ctx decides whether this is a cancel rather than an outage.
		if errors.Is(err, errRedirectBlocked) || ctx.Err() != nil {
			return nil, fmt.Errorf("fetching index: %w", err)
		}
		return nil, fmt.Errorf("%w: fetching index: %w", ErrUnreachable, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrUnreachable, res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("repository index returned HTTP %d", res.StatusCode)
	}
	cr := &countingReader{r: io.LimitReader(res.Body, maxIndexBytes+1)}
	out, err := parseIndex(cr, chart)
	if err != nil && cr.err == nil {
		// Learn whether the body overflowed the cap, which outranks a format error.
		_, _ = io.Copy(io.Discard, cr)
	}
	if cr.n > maxIndexBytes {
		return nil, errIndexTooLarge
	}
	if err != nil && cr.err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("reading index: %w", ctx.Err())
		}
		return nil, fmt.Errorf("%w: reading index: %w", ErrUnreachable, cr.err)
	}
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("reading index: %w", ctx.Err())
	}
	return out, err
}

type countingReader struct {
	r   io.Reader
	n   int64
	err error // first transport read error, io.EOF excluded
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && err != io.EOF && c.err == nil {
		c.err = err
	}
	return n, err
}

// parseIndex decodes only entries[chart][].version; empty versions are dropped.

const (
	maxIndexLine    = 1 << 20 // longest line or JSON token read; bounds buffering
	maxIndexVersion = 128
	maxIndexResults = 10_000
	maxJSONDepth    = 64
)

type versionSink struct{ out []string }

func (s *versionSink) add(v string) error {
	if v == "" || len(v) > maxIndexVersion {
		return nil
	}
	if len(s.out) >= maxIndexResults {
		return errIndexTooLarge
	}
	s.out = append(s.out, v)
	return nil
}

// parseIndex streams entries[chart][].version out of a Helm index without
// building a tree, so memory is bounded by construction, not by input shape.
// It reads JSON, or block-style YAML as Helm writes it.
func parseIndex(r io.Reader, chart string) ([]string, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		b, err := br.Peek(1)
		if err != nil {
			return nil, nil
		}
		if b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n' {
			_, _ = br.ReadByte()
			continue
		}
		var s versionSink
		if b[0] == '{' {
			err = jsonVersions(br, chart, &s)
		} else {
			err = yamlVersions(br, chart, &s)
		}
		if err != nil {
			return nil, err
		}
		return s.out, nil
	}
}

// guardReader fails a read once the decoder holds more than maxIndexLine
// bytes it has not consumed, which only a single huge token causes.
type guardReader struct {
	r    io.Reader
	dec  *json.Decoder
	read int64
}

func (g *guardReader) Read(p []byte) (int, error) {
	if g.read-g.dec.InputOffset() > maxIndexLine {
		return 0, errIndexUnsupported
	}
	n, err := g.r.Read(p)
	g.read += int64(n)
	return n, err
}

func jsonVersions(r io.Reader, chart string, s *versionSink) error {
	g := &guardReader{r: r}
	dec := json.NewDecoder(g)
	g.dec = dec
	err := jsonWalk(dec, chart, s)
	if errors.Is(err, errIndexUnsupported) || errors.Is(err, errIndexTooLarge) {
		return err
	}
	if err != nil {
		return fmt.Errorf("parsing repository index: %w", err)
	}
	return nil
}

func isDelim(t json.Token, d json.Delim) bool { v, ok := t.(json.Delim); return ok && v == d }

// skipValue consumes the rest of the value that began with tok.
func skipValue(dec *json.Decoder, tok json.Token) error {
	depth := 0
	for {
		if d, ok := tok.(json.Delim); ok {
			if d == '{' || d == '[' {
				depth++
				if depth > maxJSONDepth {
					return errIndexUnsupported
				}
			} else {
				depth--
			}
		}
		if depth == 0 {
			return nil
		}
		var err error
		if tok, err = dec.Token(); err != nil {
			return err
		}
	}
}

// objectKeys calls fn for each key of the object whose '{' was just read;
// fn must consume the value.
func objectKeys(dec *json.Decoder, fn func(key string) error) error {
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := kt.(string)
		if err := fn(key); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

// skipNext consumes the next whole value.
func skipNext(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return skipValue(dec, tok)
}

func jsonWalk(dec *json.Decoder, chart string, s *versionSink) error {
	if tok, err := dec.Token(); err != nil || !isDelim(tok, '{') {
		return err
	}
	return objectKeys(dec, func(key string) error {
		if key != "entries" {
			return skipNext(dec)
		}
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if !isDelim(tok, '{') {
			return skipValue(dec, tok)
		}
		return objectKeys(dec, func(key string) error {
			tok, err := dec.Token()
			if err != nil {
				return err
			}
			if key != chart || !isDelim(tok, '[') {
				return skipValue(dec, tok)
			}
			for dec.More() {
				tok, err := dec.Token()
				if err != nil {
					return err
				}
				if !isDelim(tok, '{') {
					if err := skipValue(dec, tok); err != nil {
						return err
					}
					continue
				}
				if err := objectKeys(dec, func(key string) error {
					tok, err := dec.Token()
					if err != nil {
						return err
					}
					if v, ok := tok.(string); ok && key == "version" {
						return s.add(v)
					}
					return skipValue(dec, tok)
				}); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		})
	})
}

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// yamlKey returns the key of a "key:" line, unquoted, and the text after the colon.
func yamlKey(content string) (key, rest string, ok bool) {
	if content == "" {
		return
	}
	if q := content[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(content[1:], q)
		if end < 0 || strings.ContainsAny(content[1:1+end], `\`) {
			return
		}
		key, content = content[1:1+end], content[end+2:]
		if !strings.HasPrefix(content, ":") {
			return
		}
		return key, strings.TrimSpace(content[1:]), true
	}
	i := strings.Index(content, ":")
	for i >= 0 && i+1 < len(content) && content[i+1] != ' ' {
		next := strings.Index(content[i+1:], ":")
		if next < 0 {
			i = -1
			break
		}
		i += 1 + next
	}
	if i < 0 {
		return
	}
	return content[:i], strings.TrimSpace(content[i+1:]), true
}

// yamlVersionValue reads a scalar version value; ok is false for anything
// that is not a plain or simply quoted single-line string.
func yamlVersionValue(rest string) (string, bool) {
	if rest == "" {
		return "", false
	}
	if q := rest[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(rest[1:], q)
		if end < 0 {
			return "", false
		}
		v := rest[1 : 1+end]
		if strings.ContainsAny(v, `\`) || (q == '\'' && strings.Contains(rest[1+end:], "''")) {
			return "", false
		}
		tail := strings.TrimSpace(rest[2+end:])
		if tail != "" && tail[0] != '#' {
			return "", false
		}
		return v, true
	}
	if strings.ContainsRune("|>&*!%@`[{#-?,]}", rune(rest[0])) {
		return "", false
	}
	if i := strings.Index(rest, " #"); i >= 0 {
		rest = strings.TrimSpace(rest[:i])
	}
	if strings.Contains(rest, ": ") || rest == "~" || strings.EqualFold(rest, "null") {
		return "", false
	}
	return rest, true
}

// yamlVersions walks the top-level entries block line by line. A field is
// matched only at the item's own field indent, so block scalar content
// (always indented deeper) cannot spoof one.
func yamlVersions(r io.Reader, chart string, s *versionSink) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxIndexLine)
	const (
		seekEntries = iota
		seekChart
		inChart
	)
	state, childIndent, keyIndent, itemIndent, fieldIndent := seekEntries, -1, 0, -1, 0
	blockIndent := -1
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \t")
		content := strings.TrimLeft(line, " ")
		if content == "" || content[0] == '#' {
			continue
		}
		ind := len(line) - len(content)
		if blockIndent >= 0 && ind > blockIndent {
			// block scalar text: any quote here is prose, not YAML
		} else {
			blockIndent = -1
			open, block := scalarStart(content)
			if open {
				return errIndexUnsupported
			}
			if block {
				blockIndent = ind
			}
		}
		switch state {
		case seekEntries:
			if ind == 0 && (content == "entries:" || strings.HasPrefix(content, "entries: #")) {
				state = seekChart
			}
		case seekChart:
			if ind == 0 {
				return nil
			}
			if childIndent < 0 {
				childIndent = ind
			}
			if ind != childIndent {
				continue
			}
			key, rest, ok := yamlKey(content)
			if !ok || key != chart {
				continue
			}
			if rest != "" && rest[0] != '#' {
				return errIndexUnsupported
			}
			state, keyIndent = inChart, ind
		case inChart:
			dash := content == "-" || strings.HasPrefix(content, "- ")
			switch {
			case itemIndent < 0:
				if ind < keyIndent || (ind == keyIndent && !dash) {
					return nil
				}
				if !dash {
					return errIndexUnsupported
				}
				itemIndent = ind
			case ind < itemIndent || (ind == itemIndent && !dash):
				return nil
			}
			if ind == itemIndent && dash {
				rest := strings.TrimLeft(content[1:], " ")
				fieldIndent = ind + 1 + (len(content) - 1 - len(rest))
				content, ind = rest, fieldIndent
			}
			if ind != fieldIndent || content == "" {
				continue
			}
			if key, rest, ok := yamlKey(content); ok && key == "version" {
				if v, ok := yamlVersionValue(rest); ok {
					if err := s.add(v); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return errIndexUnsupported
		}
		return err
	}
	return nil
}

// scalarStart inspects the value a line opens, after any "- " or "? "
// prefixes and a "key:". open reports a quoted scalar that does not close on
// this line (continuation lines could then pose as keys); block reports a
// literal or folded block scalar, whose deeper lines are prose.
func scalarStart(content string) (open, block bool) {
	for strings.HasPrefix(content, "- ") || strings.HasPrefix(content, "? ") {
		content = strings.TrimLeft(content[2:], " ")
	}
	if content == "" {
		return
	}
	if content[0] != '"' && content[0] != '\'' {
		if _, rest, ok := yamlKey(content); ok {
			content = rest
		}
	} else if end := quoteEnd(content); end > 0 {
		// quoted key: look past it for "key": value
		if after := strings.TrimLeft(content[end+1:], " "); strings.HasPrefix(after, ":") {
			content = strings.TrimLeft(after[1:], " ")
		}
	}
	if content == "" {
		return
	}
	switch content[0] {
	case '|', '>':
		return false, true
	case '"', '\'':
		return quoteEnd(content) < 0, false
	}
	return
}

// quoteEnd returns the index of the quote closing the scalar that opens
// content, or -1 when it does not close on this line.
func quoteEnd(content string) int {
	q := content[0]
	for i := 1; i < len(content); i++ {
		switch {
		case q == '"' && content[i] == '\\':
			i++
		case content[i] != q:
		case q == '\'' && i+1 < len(content) && content[i+1] == '\'':
			i++
		default:
			return i
		}
	}
	return -1
}
