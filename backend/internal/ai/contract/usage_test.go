package contract

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
)

func TestAIUsageContract(t *testing.T) {
	maximum := Usage{Bytes: 8, InputTokens: 2, OutputTokens: 3, BytesKnown: true, InputKnown: true, OutputKnown: true, CostKnown: true, CostMicros: 5, Currency: "USD"}
	if !maximum.ValidMaximum() || maximum.Tokens() != 5 || !maximum.Fits(maximum) {
		t.Fatal("valid ceiling rejected")
	}
	unknown := Usage{}
	if !unknown.Valid() || unknown.ValidMaximum() || !unknown.Fits(maximum) {
		t.Fatal("unknown usage lost")
	}
	for _, mutate := range []func(*Usage){
		func(u *Usage) { u.InputTokens = -1 }, func(u *Usage) { u.OutputTokens = math.MaxInt64 }, func(u *Usage) { u.CostKnown = false },
		func(u *Usage) { u.Currency = "usd" }, func(u *Usage) { u.BytesKnown = false }, func(u *Usage) { u.CostMicros = -1 },
	} {
		u := maximum
		mutate(&u)
		if u.Valid() || u.Fits(maximum) {
			t.Errorf("accepted invalid value %+v", u)
		}
	}
	for _, mutate := range []func(*Usage){
		func(u *Usage) { u.OutputTokens++ }, func(u *Usage) { u.Bytes++ }, func(u *Usage) { u.Currency = "EUR" }, func(u *Usage) { u.CostMicros++ },
	} {
		u := maximum
		mutate(&u)
		if u.Fits(maximum) {
			t.Errorf("accepted outside ceiling %+v", u)
		}
	}
	raw, err := json.Marshal(Request{Scope: Scope{SessionID: "never-serialize"}})
	if err != nil || bytes.Contains(raw, []byte("never-serialize")) {
		t.Fatal("internal request scope escaped")
	}
}
