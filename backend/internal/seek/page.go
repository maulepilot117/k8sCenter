// Package seek encodes a position, never a grant. Callers reapply the
// current filters and access predicates to every page.
package seek

import (
	"encoding/base64"
	"errors"
	"github.com/google/uuid"
	"strconv"
	"strings"
	"time"
)

// Page is request-local. A nil *Page selects legacy offset and total mode.
// Request cursor=start, then supply metadata.continue until it is absent.
type Page struct {
	Time time.Time
	ID   string
	Next string
}

func Encode(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano) + "|" + id))
}
func Parse(s string, uuidID bool) (*Page, error) {
	invalid := errors.New("invalid page cursor")
	if s == "start" {
		return &Page{}, nil
	}
	if len(s) > 96 {
		return nil, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, invalid
	}
	instant, id, ok := strings.Cut(string(raw), "|")
	t, err := time.Parse(time.RFC3339Nano, instant)
	if !ok || err != nil || Encode(t, id) != s {
		return nil, invalid
	}
	if uuidID {
		u, err := uuid.Parse(id)
		if err != nil || u.String() != id {
			return nil, invalid
		}
	} else if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
		return nil, invalid
	}
	return &Page{Time: t, ID: id}, nil
}
