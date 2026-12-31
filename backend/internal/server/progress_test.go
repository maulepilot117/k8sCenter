package server

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestAnswerProgressDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reads := 0
		wake := make(chan struct{})
		time.AfterFunc(100*time.Millisecond, func() { close(wake) })
		next := func(context.Context, int64, string) (contract.AnswerEvent, bool, error) {
			reads++
			return contract.AnswerEvent{}, time.Since(start) >= 100*time.Millisecond, nil
		}
		streamWithProgress(httptest.NewRecorder(), httptest.NewRequest("GET", "/events?after=0", nil), next, func() <-chan struct{} { return wake })
		t.Logf("elapsed=%v reads=%d", time.Since(start), reads)
		if time.Since(start) > 150*time.Millisecond || reads != 2 {
			t.Fatal("missed wake")
		}
	})
}

func TestLostProgressFallsBackToAuthorizedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reads := 0
		next := func(context.Context, int64, string) (contract.AnswerEvent, bool, error) {
			reads++
			return contract.AnswerEvent{}, time.Since(start) >= 3*time.Second, nil
		}
		rec := httptest.NewRecorder()
		wake := make(chan struct{})
		streamWithProgress(rec, httptest.NewRequest("GET", "/events?after=0", nil), next, func() <-chan struct{} { return wake })
		t.Logf("idle 3s reads=%d", reads)
		if reads != 5 || rec.Code != 204 {
			t.Fatal(reads, rec.Code)
		}
	})
}
