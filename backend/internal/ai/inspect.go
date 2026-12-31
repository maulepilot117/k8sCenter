package ai

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Match these on a second, compact view so punctuation, case and whitespace
// (including JSON string boundaries) cannot split a sensitive name.
var credentialTerm = []string{
	"password", "passwd", "passphrase", "credential", "secret", "token",
	"passcode", "onetimecode", "recoverycode", "backupcode", "verificationcode",
	// A compact compound has no boundary around the short label.
	"otpcode", "mfacode", "2facode", "authcode", "securitycode",
	"otpvalue", "mfavalue", "2favalue", "onetimepin", "otppin", "mfapin", "2fapin",
	"bearer", "authorization", "cookie", "sessionid", "apikey", "accesskey",
	"privatekey", "clientkey", "signingkey", "tlskey", "sshkey", "encryptionkey",
	"clientcertificate", "kubeconfig", "dockerconfig", "dockercfg", "stringdata",
	"binarydata", "connectionstring", "databaseurl", "webhookurl", "signature",
	"base64", "githubpat", "skproj", "skant", "xoxb", "xoxp",
	"basic", "pwd", "dbpass", "requirepass", "masterauth", "passvalue", "authvalue", "idrsa", "ided25519",
	// Common aligned base64 prefixes of password, secret, token and Bearer.
	"cgfzc3dvcm", "c2vjcmv0", "dg9rzw", "qmvhcmvy",
}

// Group the fixed terms by their first three bytes. A bucket only
// selects candidates. A full byte match is always required and collisions
// can only cost an extra comparison. inspectionKey already yields ASCII.
func prefixBucket(s string) uint16 {
	return (uint16(s[0])*193 + uint16(s[1])*31 + uint16(s[2])) & 4095
}

var credentialIndex = func() [4096][]string {
	var table [4096][]string
	for _, term := range credentialTerm {
		if len(term) < 3 {
			panic("credential terms require at least three bytes")
		}
		k := prefixBucket(term)
		table[k] = append(table[k], term)
	}
	return table
}()

func containsCredential(key string) bool {
	for len(key) >= 3 {
		for _, term := range credentialIndex[prefixBucket(key)] {
			if strings.HasPrefix(key, term) {
				return true
			}
		}
		key = key[1:]
	}
	return false
}

// A manifest in a prompt or tool response must not bypass the typed source
// and per-field grants. Reject incomplete JSON and arrays of string fragments
// whose boundaries may hide otherwise identifiable content.
func manifestText(raw []byte, text, key string) bool {
	if strings.Contains(key, "apiversion") && strings.Contains(key, "kind") {
		return true
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) != 0 && trimmed[0] == '{' && !json.Valid(trimmed) {
		return true
	}
	for i := strings.IndexByte(text, '['); i >= 0; i = strings.IndexByte(text, '[') {
		text = text[i+1:]
		if strings.HasPrefix(strings.TrimLeft(text, " \t\r\n"), `"`) {
			return true
		}
	}
	return false
}

// Check short forms and token prefixes on the original boundaries. Anchor
// the expression so a long run is examined only once.
var credentialSyntax = regexp.MustCompile(`^(?:-u$|--user$|(?:sk|rk|pk|gh[pousr]|glpat|hf)[_-]|(?:akia|asia)[a-z0-9]{16}|aiza[a-z0-9_-]{10}|eyj[a-z0-9_-]{4})`)

var inspectionUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
var bootstrapSyntax = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}`)

// Short authentication codes need a label check independent of length.
// Match separators including underscores without treating "hotpatch" as HOTP.
var codeLabel = regexp.MustCompile(`(^|[^a-z0-9])([th]?otp|2fa|mfa)([^a-z0-9]|$)`)

// Scan one base64/URL-safe run at a time. A canonical Kubernetes UID is
// common in approved metadata. Reject other long runs and padded values.
func opaqueText(text string, checkLength bool) bool {
	start := 0
	for i := 0; i <= len(text); i++ {
		if i < len(text) {
			c := text[i]
			if 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '+' || c == '/' {
				continue
			}
		}
		run := text[start:i]
		if checkLength && len(run) >= 28 && !inspectionUUID.MatchString(run) {
			return true
		}
		if len(run) >= 2 && credentialSyntax.MatchString(run) {
			return true
		}
		if i < len(text) {
			switch text[i] {
			case '.':
				if len(run) == 6 && bootstrapSyntax.MatchString(text[start:]) {
					return true
				}
			case ' ', '\t', '\r', '\n':
				if strings.HasSuffix(run, "pass") || strings.HasSuffix(run, "auth") || run == "dsn" || run == "sig" {
					return true
				}
			case '%':
				if i+2 < len(text) && strings.ContainsRune("0123456789abcdef", rune(text[i+1])) && strings.ContainsRune("0123456789abcdef", rune(text[i+2])) {
					return true
				}
			case '=', ':':
				if text[i] == '=' && len(run) >= 6 && (i+1 == len(text) || strings.ContainsRune("= \t\r\n\"',}]", rune(text[i+1]))) {
					return true
				}
				left := strings.TrimRight(text[:i], " \t\r\n\"'")
				for _, term := range []string{"pass", "auth", "key", "sig", "session", "dsn", "kind", "spec", "apiversion", "data"} {
					if strings.HasSuffix(left, term) {
						return true
					}
				}
			}
		}
		start = i + 1
	}
	return false
}

func inspectionKey(text string) string {
	// Only lowercase ASCII letters and digits survive this projection.
	// Copy consecutive runs directly, including after non-ASCII input.
	var key strings.Builder
	start := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		if 'a' <= c && c <= 'z' || '0' <= c && c <= '9' {
			continue
		}
		if start == 0 {
			key.Grow(len(text))
		}
		key.WriteString(text[start:i])
		start = i + 1
	}
	if start == 0 {
		return text
	}
	key.WriteString(text[start:])
	return key.String()
}

// safeText screens a complete, bounded value before any part is released.
// This is a heuristic backstop to field selection, never a grant to export
// arbitrary objects. Reject the entire value on uncertainty.
func safeText(raw []byte) bool {
	return inspectText(raw, true)
}

func inspectText(raw []byte, checkLength bool) bool {
	if len(raw) > maxSourceBytes || !utf8.Valid(raw) {
		return false
	}
	// A single compatibility character can expand to a whole phrase.
	// Bound decomposed bytes before allocating the inspection views.
	if !norm.NFKD.IsNormal(raw) {
		reader := norm.NFKD.Reader(bytes.NewReader(raw))
		normalized, err := io.ReadAll(io.LimitReader(reader, maxSourceBytes+1))
		if err != nil || len(normalized) > maxSourceBytes {
			return false
		}
		raw = normalized
	}
	// Lowercase without retaining a second plaintext copy of the input.
	var lower strings.Builder
	lower.Grow(len(raw))
	for i := 0; i < len(raw); {
		c := raw[i]
		if c < utf8.RuneSelf {
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			lower.WriteByte(c)
			i++
		} else {
			r, n := utf8.DecodeRune(raw[i:])
			lower.WriteRune(unicode.ToLower(r))
			i += n
		}
	}
	text := lower.String()
	// Don't guess how many escaping layers a downstream reader might undo.
	if len(text) > maxSourceBytes || strings.ContainsAny(text, "\\@") || strings.Contains(text, "&#") || strings.Contains(text, "/sk-") {
		return false
	}
	for _, r := range text {
		if r == utf8.RuneError || !unicode.IsPrint(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	key := inspectionKey(text)
	if containsCredential(key) {
		return false
	}
	// Every alternative in codeLabel contains one of these literal
	// fragments. Keep the full boundary check whenever one occurs.
	if (strings.Contains(text, "otp") || strings.Contains(text, "2fa") || strings.Contains(text, "mfa")) && codeLabel.MatchString(text) {
		return false
	}
	return !manifestText(raw, text, key) && !opaqueText(text, checkLength)
}

// A credential-bearing ConfigMap key remains forbidden even if individually
// requested and the value itself looks harmless.
func safeFieldName(key string) bool {
	if !safeText([]byte(key)) {
		return false
	}
	// ConfigMap keys have already passed Kubernetes ASCII key validation.
	name := inspectionKey(strings.ToLower(key))
	for _, term := range []string{"pass", "pwd", "auth", "key", "session", "dsn", "pem", "cert"} {
		if strings.Contains(name, term) {
			return false
		}
	}
	return name != ""
}
