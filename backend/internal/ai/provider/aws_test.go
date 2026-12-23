package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
)

type stsTransport func(*http.Request) (*http.Response, error)

func (f stsTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func stsSuccess() []byte {
	return []byte(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
      <AssumeRoleResult><Credentials>
        <AccessKeyId>ASIAEXAMPLESESSION01</AccessKeyId>
        <SecretAccessKey>fake-temporary-secret</SecretAccessKey>
        <SessionToken>test-session-token</SessionToken>
        <Expiration>` + time.Now().UTC().Add(15*time.Minute).Format(time.RFC3339) + `</Expiration>
      </Credentials></AssumeRoleResult>
    </AssumeRoleResponse>`)
}

func TestSignBedrock(t *testing.T) {
	t.Setenv("AWS_ENDPOINT_URL_STS", "https://ambient.invalid")
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
	t.Setenv("AWS_REGION", "eu-north-1")
	id := ai.CloudIdentity{Principal: "arn:aws:iam::123456789012:role/ai", Region: "us-east-1"}
	key := []byte(`{"accessKeyId":"test-source","secretAccessKey":"fake-source-secret"}`)
	body := []byte(`{"messages":[{"role":"user","content":[{"text":"prompt"}]}]}`)
	good := string(stsSuccess())
	expired := good[:strings.Index(good, "<Expiration>")] + "<Expiration>2000-01-01T00:00:00Z" + good[strings.Index(good, "</Expiration>"):]
	for _, tc := range []struct {
		name     string
		status   int
		response string
		want     error
	}{
		{"success", 200, good, nil},
		{"expired", 200, expired, ErrAuthentication},
		{"missing token", 200, strings.Replace(good, "test-session-token", "", 1), ErrAuthentication},
		{"denied", 403, `<ErrorResponse><Error><Code>AccessDenied</Code><Message>private</Message></Error></ErrorResponse>`, ErrAuthentication},
		{"rate limited", 400, `<ErrorResponse><Error><Code>Throttling</Code><Message>private</Message></Error></ErrorResponse>`, ErrRateLimited},
		{"no retry", 503, "private", errProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: stsTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				defer r.Body.Close()
				if *r.URL != (url.URL{Scheme: "https", Host: "sts.us-east-1.amazonaws.com", Path: "/"}) || r.Method != http.MethodPost {
					t.Fatalf("unbound STS request: %+v", *r.URL)
				}
				auth := r.Header.Get("Authorization")
				if !strings.Contains(auth, "Credential=test-source/") || !strings.Contains(auth, "/us-east-1/sts/aws4_request") || r.Header.Get("X-Amz-Security-Token") != "" {
					t.Fatal("wrong STS signer")
				}
				b, err := io.ReadAll(r.Body)
				if err != nil || bytes.Contains(b, []byte("prompt")) || bytes.Contains(b, []byte("fake-source-secret")) {
					t.Fatal("wrong STS payload")
				}
				f, err := url.ParseQuery(string(b))
				if err != nil || f.Get("Action") != "AssumeRole" || f.Get("RoleArn") != id.Principal || f.Get("RoleSessionName") != "k8scenter" || f.Get("DurationSeconds") != "900" {
					t.Fatal("wrong STS role request")
				}
				return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.response)), Request: r}, nil
			})}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://bedrock-runtime.us-east-1.amazonaws.com/model/example:0/converse-stream", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			err = signBedrock(req, body, key, id, client)
			if calls != 1 || err != tc.want {
				t.Fatalf("calls %d, err %v, want %v", calls, err, tc.want)
			}
			auth := req.Header.Get("Authorization")
			if err != nil {
				if auth != "" || req.Header.Get("X-Amz-Security-Token") != "" {
					t.Fatal("signed after STS failure")
				}
				return
			}
			hash := sha256.Sum256(body)
			if !strings.Contains(auth, "Credential=ASIAEXAMPLESESSION01/") || !strings.Contains(auth, "/us-east-1/bedrock/aws4_request") ||
				req.Header.Get("X-Amz-Security-Token") != "test-session-token" || req.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(hash[:]) {
				t.Fatal("Bedrock signature did not bind role session, region and payload")
			}
		})
	}
}

func TestBedrockCredentials(t *testing.T) {
	id := ai.CloudIdentity{Principal: "arn:aws:iam::123456789012:role/ai", Region: "us-east-1"}
	client := &http.Client{Transport: stsTransport(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected STS request"); return nil, nil })}
	for _, key := range []string{
		`{"secretAccessKey":"s"}`,
		`{"accessKeyId":"a","secretAccessKey":""}`,
		`{"accessKeyId":"a","secretAccessKey":"s","credential_process":"forbidden"}`,
		`{"accessKeyId":"a","secretAccessKey":"s","accessKeyId":"b"}`,
		`{"AccessKeyId":"a","secretAccessKey":"s"}`,
		`{"accessKeyId":"a","secretAccessKey":"s"}{}`,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://bedrock-runtime.us-east-1.amazonaws.com/model/example/converse-stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := signBedrock(req, nil, []byte(key), id, client); err != ErrAuthentication {
			t.Fatalf("invalid key returned %v", err)
		}
	}
}
