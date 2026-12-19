package store

import (
	"bytes"
	"testing"
)

func TestEncryptDecrypt(t *testing.T) {
	const key = "master-secret"
	plain := []byte("kubeconfig bearer token")

	sealed, err := Encrypt(plain, key)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	got, err := Decrypt(sealed, key)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("round trip = %q, %v; want %q", got, err, plain)
	}

	// A fresh nonce per call: the same text never seals to the same bytes.
	again, err := Encrypt(plain, key)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if bytes.Equal(sealed, again) {
		t.Error("two encryptions of the same text are identical")
	}

	tampered := bytes.Clone(sealed)
	tampered[len(tampered)-1] ^= 1

	for name, tc := range map[string]struct {
		data []byte
		key  string
	}{
		"wrong key":  {sealed, "other-secret"},
		"tampered":   {tampered, key},
		"too short":  {sealed[:5], key},
		"empty":      {nil, key},
		"empty key":  {sealed, ""},
		"nonce only": {sealed[:12], key},
	} {
		if out, err := Decrypt(tc.data, tc.key); err == nil {
			t.Errorf("%s: Decrypt = %q, nil; want an error", name, out)
		}
	}

	if _, err := Encrypt(plain, ""); err == nil {
		t.Error("Encrypt with an empty key succeeded")
	}
}
