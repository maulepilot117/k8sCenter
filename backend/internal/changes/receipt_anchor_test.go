package changes

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestReceiptAnchorsAreExclusive(t *testing.T) {
	id := uuid.NewString()
	for _, q := range []string{"?after=", "?before=invalid", "?after=" + uuid.Nil.String(), "?before=" + id + "&after=" + id, "?after=" + id + "&after=" + id} {
		hs := newHarness(t)
		w := hs.do(t, hs.h.HandleList, http.MethodGet, request{user: testUser, query: q})
		expectError(t, w, http.StatusBadRequest, "invalid receipt anchor")
		if len(hs.reader.calls) != 0 {
			t.Fatal("invalid anchor reached the store")
		}
	}
}
