package ai

import (
	"crypto/sha256"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func TestScreenDecisions(t *testing.T) {
	h := sha256.New()
	count := 0
	check := func(s string) {
		for _, full := range []bool{true, false} {
			fmt.Fprintln(h, inspectText([]byte(s), full))
			count++
		}
	}
	for _, s := range []string{"", "\xff", "ＡＰＩ　ＫＥＹ", "t.оken", "\\u0070", "\u202e", "x\x00x", "\ufdfa", "apiVersion: v1\nkind: ConfigMap", strings.Repeat("a ", maxSourceBytes/2), strings.Repeat(" ", maxSourceBytes+1)} {
		check(s)
	}
	for _, s := range credentialTerm {
		check(s)
		check(strings.Join(strings.Split(strings.ToUpper(s), ""), " \t.🥕-"))
		check("prefix" + s + "suffix")
	}
	random := rand.New(rand.NewSource(41))
	for i := 0; i < 5000; i++ {
		b := make([]byte, random.Intn(240))
		for j := range b {
			b[j] = byte(32 + random.Intn(95))
		}
		if i%2 == 0 {
			b = append(b, credentialTerm[i%len(credentialTerm)]...)
		}
		check(string(b))
	}
	t.Logf("decisions=%d digest=%x", count, h.Sum(nil))
	// Golden corpus from the pre-index screening implementation.
	if fmt.Sprintf("%x", h.Sum(nil)) != "ff6e0f418ea6db4639a360ae0e9fdbbded5ad7e0c39cbff0bcd0518288fb8931" {
		t.Fatal("screening decision changed; inspect each difference before updating")
	}

}

func FuzzCredentialIndex(f *testing.F) {
	for _, term := range credentialTerm {
		f.Add(term)
		f.Add("xyz" + term + "abc")
	}
	f.Fuzz(func(t *testing.T, key string) {
		want := false
		for _, term := range credentialTerm {
			if strings.Contains(key, term) {
				want = true
				break
			}
		}
		if containsCredential(key) != want {
			t.Fatal("matcher differs from full scan")
		}
	})
}
