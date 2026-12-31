package seek

import (
	"testing"
	"time"
)

func TestPage(t *testing.T) {
	for _, kind := range []bool{false, true} {
		id := "42"
		if kind {
			id = "b14885c8-cba8-43b7-b2eb-80a8a0123d84"
		}
		now := time.Unix(123, 456000)
		token := Encode(now, id)
		page, err := Parse(token, kind)
		if err != nil || !page.Time.Equal(now) || page.ID != id {
			t.Fatal(page, err)
		}
		for _, bad := range []string{"", "-1", "junk", token + "=", Encode(now, "other"), Encode(now, "-1")} {
			if _, err := Parse(bad, kind); err == nil {
				t.Fatal("accepted", bad)
			}
		}
	}
}
