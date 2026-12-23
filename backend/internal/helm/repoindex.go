package helm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/kubecenter/kubecenter/internal/k8s"
)

var errIndexUnsupported = errors.New("unsupported repository index format; link its Artifact Hub package instead")

const (
	maxIndexBytes  = 64 << 20 // streamed, so memory does not scale with it
	maxIndexRedirs = 3
	maxChartURLLen = 2048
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
	if u.String() != raw { // alerts quote the URL into Slack mrkdwn: no raw <, >, | or spaces
		return errors.New("repository URL must be percent-encoded (no spaces or characters such as < > |)")
	}
	return checkAddr(ctx, raw)
}

// checkAddr checks the address behind raw. A failed lookup says nothing about
// the address, so it is ErrUnreachable; a refused one is ErrRepoURLNotAllowed.
func checkAddr(ctx context.Context, raw string) error {
	err := validateURL(ctx, raw)
	if err == nil {
		return nil
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return fmt.Errorf("%w: %w", ErrRepoURLNotAllowed, err)
}

// ErrRepoURLNotAllowed wraps an address check failure. Its cause can name
// what the host resolves to, so a client is sent only this error's text.
var ErrRepoURLNotAllowed = errors.New("Repository URL must be a public http(s) address") //nolint:staticcheck // shown to users as is

// safeClient is the HTTP client for fetching from a user-linked source: no
// proxy, the SSRF-safe dialer, and every redirect hop re-validated.
func safeClient(maxRedirs int, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: noPlainAuth{&http.Transport{DialContext: dialContext, Proxy: nil}},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirs {
				return fmt.Errorf("%w: too many redirects", errRedirectBlocked)
			}
			if err := checkAddr(req.Context(), req.URL.String()); errors.Is(err, ErrUnreachable) {
				return err
			} else if err != nil {
				return fmt.Errorf("%w: %w", errRedirectBlocked, err)
			}
			// Go keeps Authorization on a redirect to the same hostname at
			// another port or scheme; credentials stay with their origin.
			if !sameOrigin(req.URL, via[0].URL) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

// errPlainHTTPAuth: a request carrying credentials or a token was about to go
// out over plain http, so it was not sent.
var errPlainHTTPAuth = errors.New("refused to send credentials over plain http")

// noPlainAuth refuses any request that carries Authorization to a non-https
// URL: a repository on http, a downgrade, or a registry naming an http token realm.
type noPlainAuth struct{ next http.RoundTripper }

func (t noPlainAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "" && !strings.EqualFold(req.URL.Scheme, "https") && !plainHTTPAuthOK(req.URL) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errPlainHTTPAuth
	}
	return t.next.RoundTrip(req)
}

func (t noPlainAuth) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// sameOrigin reports whether a and b share scheme, host and port.
func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "http") {
			return "80"
		}
		return "443"
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

// setCreds sets basic auth on one request; nil sets nothing. Credentials go
// per request, never on a transport, so no other request can carry them.
func setCreds(req *http.Request, creds *RepoCredentials) {
	if creds != nil {
		req.SetBasicAuth(creds.Username, creds.Password)
	}
}

// RepoVersions returns the versions of chart listed in <repoURL>/index.yaml.
// creds, when set, go to the index request only.
func RepoVersions(ctx context.Context, repoURL, chart string, creds *RepoCredentials) ([]string, error) {
	var s versionSink
	if err := streamIndex(ctx, repoURL, chart, creds, &s); err != nil {
		return nil, err
	}
	return s.out, nil
}

// streamIndex fetches <repoURL>/index.yaml and streams entries[chart] into s.
func streamIndex(ctx context.Context, repoURL, chart string, creds *RepoCredentials, s *versionSink) error {
	if err := ValidateRepoURL(ctx, repoURL); err != nil {
		return err
	}
	client := safeClient(maxIndexRedirs, indexTimeout)
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(repoURL, "/")+"/index.yaml", nil)
	if err != nil {
		return fmt.Errorf("building index request: %w", err)
	}
	req.Header.Set("User-Agent", indexUserAgent)
	setCreds(req, creds)
	res, err := client.Do(req)
	if err != nil {
		// The client's own Timeout also matches DeadlineExceeded, so only the
		// caller's ctx decides whether this is a cancel rather than an outage.
		if errors.Is(err, errPlainHTTPAuth) {
			return fmt.Errorf("%w: fetching index: %w", errChartUnreadable, err)
		}
		if errors.Is(err, errRedirectBlocked) || ctx.Err() != nil {
			return fmt.Errorf("fetching index: %w", err)
		}
		return fmt.Errorf("%w: fetching index: %w", ErrUnreachable, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		return fmt.Errorf("%w: HTTP %d", ErrUnreachable, res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("repository index returned HTTP %d", res.StatusCode)
	}
	cr := &countingReader{r: io.LimitReader(res.Body, maxIndexBytes+1)}
	err = parseIndexInto(cr, chart, s)
	if err != nil && cr.err == nil {
		// Learn whether the body overflowed the cap, which outranks a format error.
		_, _ = io.Copy(io.Discard, cr)
	}
	if cr.n > maxIndexBytes {
		return errIndexTooLarge
	}
	// A transport failure decides the outcome even when the parser saw no
	// document yet (a repo that stalls before its first byte).
	if cr.err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("reading index: %w", ctx.Err())
		}
		return fmt.Errorf("%w: reading index: %w", ErrUnreachable, cr.err)
	}
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("reading index: %w", ctx.Err())
	}
	return err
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

const (
	maxIndexLine    = 1 << 20 // longest line or JSON token read; bounds buffering
	maxIndexVersion = 128
	maxIndexResults = 10_000
	maxJSONDepth    = 64
)

type versionSink struct {
	out []string
	// want, when set, captures the first urls item of the entry at that
	// version into found. Bounded: one string, whatever the index holds.
	want, found string
	curMatch    bool
	curURL      string
}

// itemStart begins a chart entry.
func (s *versionSink) itemStart() { s.curMatch, s.curURL = false, "" }

func (s *versionSink) add(v string) error {
	if v == "" || len(v) > maxIndexVersion {
		return nil
	}
	if len(s.out) >= maxIndexResults {
		return errIndexTooLarge
	}
	s.out = append(s.out, strings.Clone(v)) // v may view the scanner's buffer
	if s.want != "" && sameVersion(v, s.want) {
		s.curMatch = true
		if s.found == "" {
			s.found = s.curURL
		}
	}
	return nil
}

// url records the entry's first urls item, in either field order.
func (s *versionSink) url(u string) {
	if u == "" || len(u) > maxChartURLLen || s.curURL != "" {
		return
	}
	s.curURL = strings.Clone(u)
	if s.curMatch && s.found == "" {
		s.found = s.curURL
	}
}

// parseIndex streams entries[chart][].version out of a Helm index without
// building a tree, so memory is bounded by construction, not by input shape.
// It reads JSON, or YAML in the block style Helm writes; anything else is
// errIndexUnsupported. Empty versions are dropped.
func parseIndex(r io.Reader, chart string) ([]string, error) {
	var s versionSink
	if err := parseIndexInto(r, chart, &s); err != nil {
		return nil, err
	}
	return s.out, nil
}

func parseIndexInto(r io.Reader, chart string, s *versionSink) error {
	br := bufio.NewReaderSize(r, 64<<10)
	// Sniff the first non-whitespace byte without consuming anything: leading
	// spaces are part of the first YAML line's indent.
	isJSON := false
	for i := 1; ; i++ {
		b, err := br.Peek(i)
		if len(b) < i {
			if err == io.EOF {
				return nil // empty, or whitespace only
			}
			if err != bufio.ErrBufferFull {
				return err
			}
			break // whitespace fills the buffer: not JSON as Helm writes it
		}
		if c := b[i-1]; c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			isJSON = c == '{'
			break
		}
	}
	if isJSON {
		return jsonVersions(br, chart, s)
	}
	return yamlVersions(br, chart, s)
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

// once refuses a second occurrence of a key that selects versions: JSON
// decoders disagree on duplicates, so the index is ambiguous.
func once(seen *bool) error {
	if *seen {
		return errIndexUnsupported
	}
	*seen = true
	return nil
}

func jsonWalk(dec *json.Decoder, chart string, s *versionSink) error {
	if tok, err := dec.Token(); err != nil || !isDelim(tok, '{') {
		return err
	}
	var entriesSeen, chartSeen bool
	return objectKeys(dec, func(key string) error {
		if key != "entries" {
			return skipNext(dec)
		}
		if err := once(&entriesSeen); err != nil {
			return err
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
			if key == chart {
				if err := once(&chartSeen); err != nil {
					return err
				}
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
				versionSeen := false
				s.itemStart()
				if err := objectKeys(dec, func(key string) error {
					if key == "version" {
						if err := once(&versionSeen); err != nil {
							return err
						}
					}
					tok, err := dec.Token()
					if err != nil {
						return err
					}
					if key == "urls" && isDelim(tok, '[') {
						for dec.More() {
							t, err := dec.Token()
							if err != nil {
								return err
							}
							if u, ok := t.(string); ok {
								s.url(u)
							} else if err := skipValue(dec, t); err != nil {
								return err
							}
						}
						_, err = dec.Token()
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

// The YAML reader accepts only the grammar Helm's serializer (sigs.k8s.io/yaml
// over yaml.v2) writes, and refuses every other line, rather than guessing
// how a YAML parser would read it. Each line is one of: blank or a comment;
// "key: value" or "- key: value" with a plain or single-line quoted key;
// "- value"; or the continuation of the multi-line scalar the previous
// structural line opened. A value is empty, [], {}, a block scalar header, a
// quoted scalar (which may span lines) or a plain scalar (which may fold
// onto deeper lines). Continuations are never read for fields.

// Kinds of value a structural line carries.
const (
	valEmpty  = iota // nothing, or a comment
	valColl          // [] or {}
	valBlock         // | or > header
	valQuoted        // quoted scalar closed on this line
	valOpen          // quoted scalar continuing on later lines
	valPlain
)

// yamlLine is a structural line: an optional "- ", then a key or a scalar.
type yamlLine struct {
	dash   bool
	col    int // column of what follows the dash
	key    string
	hasKey bool
	val    string
}

// plainStart lists characters a plain key or value must not start with: they
// open anchors, tags, aliases, flow collections, block or quoted scalars.
const plainStart = "\"'&!*?[]{}|>%@`,#:"

// badRune reports characters a line scanner and a YAML parser would read
// differently (YAML also breaks lines at NEL, LS and PS) or that are not
// valid YAML text.
func badRune(r rune) bool {
	return (r < 0x20 && r != '\t') || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 || r == 0xfeff || r == utf8.RuneError
}

// quoteEnd returns the index of the quote q closing a scalar in s, scanning
// from from, or -1 when the scalar continues past the end of s.
func quoteEnd(s string, q byte, from int) int {
	for i := from; i < len(s); i++ {
		switch {
		case q == '"' && s[i] == '\\':
			i++
		case s[i] != q:
		case q == '\'' && i+1 < len(s) && s[i+1] == '\'':
			i++
		default:
			return i
		}
	}
	return -1
}

// tailOK accepts what may follow a closed quoted scalar: nothing or a comment.
func tailOK(tail string) bool {
	return tail == "" || (tail[0] == ' ' && strings.TrimLeft(tail, " ")[0] == '#')
}

// unquote returns the text of a single-line quoted scalar; ok is false when
// it holds escapes, which are left undecoded.
func unquote(s string) (text string, ok bool) {
	inner := s[1 : len(s)-1]
	if (s[0] == '"' && strings.Contains(inner, `\`)) || (s[0] == '\'' && strings.Contains(inner, "''")) {
		return "", false
	}
	return inner, true
}

func parseYAMLLine(content string, ind int) (l yamlLine, ok bool) {
	l.col = ind
	if content == "-" || strings.HasPrefix(content, "- ") {
		rest := strings.TrimLeft(content[1:], " ")
		l.dash, l.col, content = true, ind+len(content)-len(rest), rest
		if content == "-" || strings.HasPrefix(content, "- ") {
			return l, false // nested sequences are not written by Helm
		}
	}
	if content == "" {
		return l, l.dash
	}
	if q := content[0]; q == '"' || q == '\'' {
		e := quoteEnd(content, q, 1)
		if e > 0 && strings.HasPrefix(content[e+1:], ":") && (e+2 == len(content) || content[e+2] == ' ') {
			l.key, ok = unquote(content[:e+1])
			l.hasKey, l.val = true, strings.TrimLeft(content[e+2:], " ")
			return l, ok // an escaped key is refused rather than decoded
		}
		l.val = content
		return l, l.dash
	}
	end := len(content)
	if i := strings.Index(content, " #"); i >= 0 {
		end = i
	}
	sep := strings.Index(content[:end], ": ")
	if sep < 0 && strings.HasSuffix(content[:end], ":") {
		sep = end - 1
	}
	if sep < 0 {
		l.val = content
		return l, l.dash
	}
	key := content[:sep]
	if key == "" || strings.ContainsRune(plainStart, rune(key[0])) || strings.HasSuffix(key, " ") {
		return l, false
	}
	l.key, l.hasKey, l.val = key, true, strings.TrimLeft(content[sep+1:], " ")
	return l, true
}

// classifyValue returns the kind of v and, for a single-line scalar, its text
// ("" when it is not decoded). ok is false outside the grammar.
func classifyValue(v string) (kind int, text string, ok bool) {
	if v == "" || v[0] == '#' {
		return valEmpty, "", true
	}
	uncommented := v
	if i := strings.Index(v, " #"); i >= 0 {
		uncommented = strings.TrimRight(v[:i], " ")
	}
	switch v[0] {
	case '[', '{':
		return valColl, "", uncommented == "[]" || uncommented == "{}"
	case '|', '>':
		signs, digits := 0, 0
		for _, c := range uncommented[1:] {
			switch {
			case c == '+' || c == '-':
				signs++
			case c >= '1' && c <= '9':
				digits++
			default:
				return 0, "", false
			}
		}
		return valBlock, "", signs <= 1 && digits <= 1
	case '"', '\'':
		e := quoteEnd(v, v[0], 1)
		if e < 0 {
			return valOpen, "", true
		}
		text, _ = unquote(v[:e+1]) // an escaped version is skipped, not decoded
		return valQuoted, text, tailOK(v[e+1:])
	}
	if strings.ContainsRune(plainStart, rune(v[0])) || v == "-" || strings.HasPrefix(v, "- ") ||
		strings.Contains(uncommented, ": ") || strings.HasSuffix(uncommented, ":") {
		return 0, "", false
	}
	return valPlain, uncommented, true
}

// yamlVersions validates every line against Helm's grammar and collects the
// version field of each item of entries[chart]. A field is matched only at
// the item's own field indent, and never inside a scalar.
func yamlVersions(r io.Reader, chart string, s *versionSink) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxIndexLine)
	const (
		seekEntries = iota
		seekChart
		inChart
		done
	)
	var (
		state                                         = seekEntries
		rootSeen, entriesSeen, chartSeen, versionSeen bool
		childIndent, keyIndent, itemIndent, fieldInd  = -1, 0, -1, -1
		// the multi-line scalar still open, the column owning it, its quote
		open, owner = valEmpty, 0
		quote       byte
		// a plain version is final only once no continuation line follows
		pending    string
		hasPending bool
		inURLs     bool // the item's "urls:" sequence is open
	)
	commit := func() error {
		if !hasPending {
			return nil
		}
		hasPending = false
		if pending == "~" || strings.EqualFold(pending, "null") {
			return nil
		}
		return s.add(pending)
	}
	for n := 1; sc.Scan(); n++ {
		// A view of the scanner's buffer, valid until the next Scan: copying
		// every line of a 64 MiB index would churn the heap.
		b := sc.Bytes()
		line := strings.TrimSuffix(unsafe.String(unsafe.SliceData(b), len(b)), "\r")
		if n == 1 {
			line = strings.TrimPrefix(line, "\ufeff")
		}
		if strings.ContainsFunc(line, badRune) {
			return errIndexUnsupported
		}
		content := strings.TrimLeft(line, " ")
		ind := len(line) - len(content)
		content = strings.TrimRight(content, " ")
		if open == valBlock {
			if content == "" || ind > owner {
				continue // block scalar text, tabs included
			}
			open = valEmpty
		}
		if strings.ContainsRune(line, '\t') {
			return errIndexUnsupported
		}
		switch open {
		case valOpen:
			if content == "" {
				continue
			}
			if ind <= owner {
				return errIndexUnsupported
			}
			if e := quoteEnd(content, quote, 0); e >= 0 {
				if !tailOK(content[e+1:]) {
					return errIndexUnsupported
				}
				open = valEmpty
			}
			continue
		case valPlain:
			if content == "" {
				continue
			}
			if ind > owner {
				if hasPending {
					return errIndexUnsupported // a version folded onto more lines
				}
				continue
			}
			open = valEmpty
			if err := commit(); err != nil {
				return err
			}
		}
		if content == "" || content[0] == '#' || (n == 1 && content == "---") {
			continue
		}
		l, ok := parseYAMLLine(content, ind)
		if !ok || (ind == 0 && !l.hasKey) || (ind == 0 && l.dash) {
			return errIndexUnsupported
		}
		kind, text, ok := classifyValue(l.val)
		if !ok {
			return errIndexUnsupported
		}
		if kind == valPlain || kind == valOpen || kind == valBlock {
			open, owner = kind, l.col
			if !l.hasKey {
				owner = ind
			}
			quote = l.val[0]
		}

		if ind > 0 && !rootSeen {
			return errIndexUnsupported // Helm writes the root mapping at column 0
		}
		if ind == 0 {
			rootSeen = true
			if l.key == "entries" {
				if entriesSeen {
					return errIndexUnsupported
				}
				entriesSeen, state, childIndent = true, done, -1
				if kind == valEmpty {
					state = seekChart
				}
			} else if state != seekEntries {
				state = done
			}
			continue
		}
		if state == inChart && (ind < keyIndent || (ind == keyIndent && !l.dash)) {
			state = seekChart
		}
		switch state {
		case seekChart:
			if childIndent < 0 {
				childIndent = ind
			}
			if ind == childIndent && !l.dash && l.hasKey && l.key == chart {
				if chartSeen {
					return errIndexUnsupported
				}
				chartSeen = true
				if kind == valEmpty {
					state, keyIndent, itemIndent = inChart, ind, -1
				}
			}
		case inChart:
			if itemIndent < 0 {
				if !l.dash {
					return errIndexUnsupported
				}
				itemIndent = ind
			}
			if l.dash && ind == itemIndent {
				fieldInd, versionSeen, inURLs = -1, false, false
				s.itemStart()
				if l.hasKey {
					fieldInd = l.col
				}
			} else if l.dash && inURLs && !l.hasKey && ind >= fieldInd {
				// shortcut: a plain url folded onto continuation lines is read
				// truncated and then fails to download; upgrade if a repo does it.
				if kind == valPlain || kind == valQuoted {
					s.url(text)
				}
				continue
			} else if l.dash || ind != fieldInd {
				continue
			}
			inURLs = l.hasKey && l.key == "urls" && kind == valEmpty
			if !l.hasKey || l.key != "version" {
				continue
			}
			if versionSeen {
				return errIndexUnsupported
			}
			versionSeen = true
			switch kind {
			case valPlain:
				pending, hasPending = strings.Clone(text), true
			case valQuoted:
				if err := s.add(text); err != nil {
					return err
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
	if open == valOpen {
		return errIndexUnsupported
	}
	return commit()
}

// plainHTTPAuthOK is a test seam: whether a request to u may carry
// Authorization over plain http. Production answers false for every URL.
var plainHTTPAuthOK = func(*url.URL) bool { return false }
