package provider

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

var (
	ErrAuthentication       = errors.New("AI provider access denied")
	ErrRateLimited          = errors.New("AI provider throttled")
	ErrModelUnavailable     = errors.New("AI model unavailable")
	ErrDiscoveryUnsupported = errors.New("AI model discovery unsupported")
)

func gatewayError(status int) error {
	switch status {
	case 401, 403:
		return ErrAuthentication
	case 402:
		return contract.ErrBudgetExceeded
	case 429:
		return ErrRateLimited
	case 404:
		return ErrModelUnavailable
	default:
		return errProvider
	}
}

// Map only recognized categories. Never expose a wrapped SDK or HTTP error.
func providerError(err error) error {
	for _, safe := range []error{ErrAuthentication, ErrRateLimited, ErrModelUnavailable, ErrDiscoveryUnsupported, contract.ErrBudgetExceeded} {
		if errors.Is(err, safe) {
			return safe
		}
	}
	return errProvider
}

func jsonObject(b []byte) bool {
	b = bytes.TrimSpace(b)
	return len(b) > 0 && b[0] == '{' && jsontext.Value(b).IsValid()
}

// Reject large collections before a typed decoder allocates output items.
// Bound nesting separately from the decoded byte budget.
func validEvent(raw []byte) bool {
	if bytes.Equal(raw, []byte("[DONE]")) {
		return true
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	if dec.PeekKind() != '{' {
		return false
	}
	// encoding/json also matches fields case-insensitively. Reject aliases
	// that would silently overwrite an earlier finish reason or usage count.
	var fields [65]map[string]bool
	for range 32768 {
		depth := dec.StackDepth()
		kind, index := dec.StackIndex(depth)
		token, err := dec.ReadToken()
		if err != nil || dec.StackDepth() > 64 {
			return false
		}
		if token.Kind() == '{' {
			fields[depth+1] = make(map[string]bool)
		}
		if token.Kind() == '"' && kind == '{' && index%2 == 0 {
			name := strings.ToUpper(token.String())
			if fields[depth][name] {
				return false
			}
			fields[depth][name] = true
		}
		if dec.StackDepth() == 0 {
			return dec.PeekKind() == 0 && len(bytes.TrimSpace(raw[dec.InputOffset():])) == 0
		}
	}
	return false
}

// readSSE accepts comments and multiline data. Only a blank line completes
// an event. An unterminated final frame must not finalize tool arguments.
func readSSE(r io.Reader, onData func([]byte) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), maxResponseBytes)
	var data []byte
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			if len(data) > 0 {
				if !validEvent(data[:len(data)-1]) {
					return errProvider
				}
				if err := onData(data[:len(data)-1]); err != nil {
					return err
				}
				data = nil
			}
			continue
		}
		key, value, _ := bytes.Cut(line, []byte(":"))
		switch string(key) {
		case "data":
			value = bytes.TrimPrefix(value, []byte(" "))
			if len(data)+len(value)+1 > maxResponseBytes {
				return errProvider
			}
			data = append(data, value...)
			data = append(data, '\n')
		case "", "event", "id", "retry":
		default:
			return errProvider
		}
	}
	if scanner.Err() != nil || len(data) != 0 {
		return errProvider
	}
	return nil
}
