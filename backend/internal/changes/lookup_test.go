package changes

import (
	"github.com/google/uuid"
	"testing"
)

func TestMissingOperationReceipt(t *testing.T) {
	if r, err := NewService(nil, nil).Get(t.Context(), uuid.New()); err == nil || r != nil {
		t.Fatal("receipt reader must fail closed")
	}
}
