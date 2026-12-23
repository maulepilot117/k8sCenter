package ai

import (
	"strings"
	"testing"
)

func TestSafeText(t *testing.T) {
	for name, input := range map[string]string{
		"one-time code":           "otp: 123456",
		"compound MFA":            `{"mfaCode":"123456"}`,
		"compound OTP":            "userOtpCode=123456",
		"compound second factor":  "login2FACode: 123456",
		"passcode":                "passcode=123456",
		"time-based code":         `{"totp":"123456"}`,
		"recovery code":           "recovery_code: 543210",
		"explicit code":           "one-time code 123456",
		"untyped data JSON":       `{"data":{"db":"YWxpY2U6Ym9i"}}`,
		"untyped data YAML":       "data:\n  db: YWxpY2U6Ym9i",
		"normalization expansion": strings.Repeat("\ufdfa", 40000),
		"Redis password":          "requirepass demo-only",
		"Redis master":            "masterauth demo-only",
		"Redis auth":              "AUTH demo-only",
		"bootstrap":               "abcdef.0123456789abcdef",
		"bare pass":               "pass demo-only",
		"malformed":               "ok\xff",
		"partial rune":            "ok\xe2\x80",
		"replacement":             "ok\ufffd",
		"binary":                  "ab\x00cd",
		"terminal escape":         "abc\x1b[0m",
		"bidi":                    "ok\u202etest",
		"hidden":                  "pas\u200bsword",
		"fullwidth":               "ＰＡＳＳＷＯＲＤ＝tiny",
		"escaped JSON":            `{"nested":{"to\u006ben":"tiny"}}`,
		"invalid escape":          `{"to\u0xyzken":"tiny"}`,
		"encoded URI":             "foo?to%6Ben=tiny",
		"entity":                  "pa&#x73;sword=tiny",
		"JSON fragments":          `["Be", "ar", "er tiny"]`,
		"embedded manifest":       "observed:\nkind: Secret\ndata:\n  a: b",
		"ConfigMap YAML":          "kind: ConfigMap\ndata:\n  host: hidden",
		"Pod YAML":                "kind: Pod\nspec:\n  containers: []",
		"custom resource":         `{"metadata":{"name":"foo"},"kind":"Agent","apiVersion":"example.io/v1"}`,
		"embedded JSON":           `see {"kind":"ConfigMap","data":{"field":"hidden"}}`,
		"partial manifest":        "spec:\n  containers:\n    - name: hidden",
		"malformed object":        `{"event":`,
		"split provider":          `["s", "k-demo"]`,
		"accent":                  "pássword=tiny",
		"untyped manifest":        `{"stringData":{"hello":"tiny"}}`,
		"environment":             `{"name":"MY_API_KEY","value":"tiny"}`,
		"password":                "db-Password : tiny",
		"short name":              "DB_PASS=tiny",
		"header":                  "Proxy-Authorization: Basic dTpw",
		"auth":                    `{"auth":"dTpw"}`,
		"cookie":                  "Set-Cookie: custom=tiny",
		"signed query":            "https://store/file?sig=tiny",
		"embedded userinfo":       "connect postgres://alice:tiny@db/abc",
		"PEM":                     "-----BEGIN OPENSSH PRIVATE KEY-----",
		"kubeconfig":              "users:\n- user:\n    client-key-data: abc",
		"bearer":                  "bEaReR\ttiny",
		"basic":                   "Basic dTpw",
		"provider":                "example sk-proj-tiny",
		"provider fragment":       "sk-\nproj-tiny",
		"github":                  "ghp_example",
		"access id":               "AKIA1234567890ABCDEF",
		"jwt":                     "eyJhbGciOiJub25lIn0.e30.abc",
		"base64":                  "value: YWxwaGE6YnJhdm8=",
		"base64 unpadded":         "config: cGFzc3dvcmQ9dGlueQ",
		"base64 short":            "c2VjcmV0",
		"provider in path":        "https://example.org/v1/sk-demo",
		"split basic":             `["Ba", "sic", "dTpw"]`,
		"split assignment":        "p-w-d: tiny",
		"file reference":          "user:admin -i ~/.ssh/id_rsa",
		"malformed JWT":           "eyJhbGciOiJub25lIn0",
		"auth flag":               "curl -u alice:tiny example.org",
		"nested env":              `{"name":"DB_PASS","value":"tiny"}`,
		"opaque":                  "log: 0a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d",
		"opaque URL safe":         "value QA7bf6-XqyR19_zx8-Ng0Ed_abCdeY5F",
		"credential at end":       strings.Repeat("ok ", 10000) + "password=tiny",
		"over input bound":        strings.Repeat("ok ", 350000),
	} {
		if safeText([]byte(input)) {
			t.Errorf("allowed %s", name)
		}
	}
	for _, input := range []string{
		"pod web restarted",
		"hotpatch was applied",
		"为什么 Pod 重启了？ Café",
		"e4143018-828e-40bf-a47d-4f2bea9df37f",
		"2026-12-23T12:23:45Z\t[WARN] cpu=82%\r\nmemory=120Mi",
		"registry.example.io/tools/web:v1.0",
		"CrashLoopBackOff",
		"ProgressDeadlineExceeded",
		"ConfigMap web-env updated",
		"Deployments are a kind of workload",
		`{"message":"rolling update","replicas":2}`,
	} {
		if !safeText([]byte(input)) {
			t.Errorf("blocked benign text %q", input)
		}
	}
}

func TestSafeFieldName(t *testing.T) {
	for _, key := range []string{
		"otp", "TOTP", "code.hotp", "user_otp", "oneTimeCode", "otpCode", "userMfaCode",
		"", "foo\xff", "PASSWORD", "db.pass", "userPwd", "app.pAss_Wor-d",
		"api-key", "AUTHORIZATION", "auth", "x-Auth.Token", "session_id",
		"clientSecret", "oauth.credentials", "refreshToken", "tls.key",
		"kubeconfig", ".dockerconfigjson", "private_key", "cookie", "AWS_ACCESS_KEY_ID",
		"connectionString", "database_url", "key", "signingKey", "cert.pem",
	} {
		if safeFieldName(key) {
			t.Errorf("allowed sensitive or invalid field %q", key)
		}
	}
	for _, key := range []string{"theme", "app.yaml", "LOG_LEVEL", "server-port", "color", "hotpatch"} {
		if !safeFieldName(key) {
			t.Errorf("blocked benign field %q", key)
		}
	}
}

func BenchmarkSafeText(b *testing.B) {
	const line = "2026-12-23T12:23:45Z web restarting after failure\n"
	raw := []byte(strings.Repeat(line, (1<<20)/len(line)))
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		if !safeText(raw) {
			b.Fatal("blocked plain logs")
		}
	}
}
