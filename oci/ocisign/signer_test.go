package ocisign

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whatap/oci_metrics_exporter/model"
)

// Every identifier below is an obviously fake fixture. Keys are generated
// while the tests run and never written to the repository.
const (
	testTenancy     = "ocid1.tenancy.oc1..exampleuniqueid"
	testUser        = "ocid1.user.oc1..exampleuniqueid"
	testFingerprint = "12:34:56:78:90:ab:cd:ef:12:34:56:78:90:ab:cd:ef"
	// testKeyID is spelled out, not concatenated, so that it pins the format.
	testKeyID    = "ocid1.tenancy.oc1..exampleuniqueid/ocid1.user.oc1..exampleuniqueid/12:34:56:78:90:ab:cd:ef:12:34:56:78:90:ab:cd:ef"
	testEndpoint = "https://telemetry.ap-seoul-1.oraclecloud.com"
	testHostLine = "host: telemetry.ap-seoul-1.oraclecloud.com"
	testDate     = "Thu, 17 Dec 2026 04:05:06 GMT"
	testDateLine = "date: Thu, 17 Dec 2026 04:05:06 GMT"

	headersNoBody   = "date (request-target) host"
	headersWithBody = "date (request-target) host content-length content-type x-content-sha256"

	// Reference digests come from `openssl dgst -sha256 -binary | base64`,
	// not from the code under test.
	summarizeBody       = `{"namespace":"oci_computeagent","query":"CpuUtilization[5m].mean()","startTime":"2026-12-17T03:55:00Z","endTime":"2026-12-17T04:05:00Z"}`
	summarizeBodySHA256 = "I8t9+O7lnCv6XwUBPp22gmPJwzMgcQw/8KflT37tV0Y="
	summarizeBodyLength = "136"
	listBody            = `{"namespace":"oci_computeagent"}`
	listBodySHA256      = "46leovXvNycE1srzIWigb8Xm4Sh/kuQ/tI5lua+FyuE="
	emptyBodySHA256     = "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="

	summarizeTarget = "/20180401/metrics/actions/summarizeMetricsData?compartmentId=ocid1.compartment.oc1..exampleuniqueid&compartmentIdInSubtree=false"
	listTarget      = "/20180401/metrics/actions/listMetrics?compartmentId=ocid1.compartment.oc1..exampleuniqueid&compartmentIdInSubtree=false&limit=1000"
)

// testClock is the instant of testDate.
var testClock = time.Date(2026, time.December, 17, 4, 5, 6, 0, time.UTC)

var (
	testKeyOnce sync.Once
	testKeyRSA  *rsa.PrivateKey
	testKeyErr  error
)

// testKey returns one 2048-bit RSA key shared by the tests of this package.
func testKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	testKeyOnce.Do(func() { testKeyRSA, testKeyErr = rsa.GenerateKey(rand.Reader, 2048) })
	if testKeyErr != nil {
		t.Fatalf("generate the test RSA key: %v", testKeyErr)
	}
	return testKeyRSA
}

func generateRSA(t testing.TB, bits int) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("generate a %d-bit RSA key: %v", bits, err)
	}
	return key
}

func pemBlock(blockType string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
}

func pkcs1PEM(key *rsa.PrivateKey) []byte {
	return pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
}

func pkcs8DER(t testing.TB, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal PKCS#8: %v", err)
	}
	return der
}

func pkcs8PEM(t testing.TB, key any) []byte {
	t.Helper()
	return pemBlock("PRIVATE KEY", pkcs8DER(t, key))
}

func randomBytes(t testing.TB, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("read random bytes: %v", err)
	}
	return b
}

func testCredentials(t testing.TB) Credentials {
	t.Helper()
	return Credentials{
		TenancyOCID:   testTenancy,
		UserOCID:      testUser,
		Fingerprint:   testFingerprint,
		PrivateKeyPEM: pkcs8PEM(t, testKey(t)),
	}
}

// newTestSigner returns a signer for the shared test key whose clock is fixed
// at testClock.
func newTestSigner(t testing.TB) *signer {
	t.Helper()
	got, err := New(testCredentials(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s, ok := got.(*signer)
	if !ok {
		t.Fatalf("New returned %T, want *signer", got)
	}
	s.now = func() time.Time { return testClock }
	return s
}

func newRequest(t testing.TB, method, rawURL string, body []byte) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	r, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}
	return r
}

func lines(l ...string) string { return strings.Join(l, "\n") }

func sha256Base64(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// authorizationRE is the header format the contract fixes, parameters in the
// contract order.
var authorizationRE = regexp.MustCompile(`^Signature version="([^"]*)",keyId="([^"]*)",algorithm="([^"]*)",headers="([^"]*)",signature="([^"]*)"$`)

type authorization struct {
	version, keyID, algorithm, headers, signature string
}

func parseAuthorization(value string) (authorization, error) {
	m := authorizationRE.FindStringSubmatch(value)
	if m == nil {
		return authorization{}, errors.New(`Authorization is not Signature version="..",keyId="..",algorithm="..",headers="..",signature=".."`)
	}
	return authorization{version: m[1], keyID: m[2], algorithm: m[3], headers: m[4], signature: m[5]}, nil
}

// verifySignature checks an RSASSA-PKCS1-v1_5 SHA-256 signature the way the
// receiving side does. It shares no code with the signer.
func verifySignature(pub *rsa.PublicKey, signingString, signature string) error {
	raw, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("signature is not standard base64: %w", err)
	}
	if len(raw) != pub.Size() {
		return fmt.Errorf("signature is %d bytes, want %d", len(raw), pub.Size())
	}
	digest := sha256.Sum256([]byte(signingString))
	return rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], raw)
}

// rebuildSigningString builds the signing string from the request as it is
// about to be sent: one "name: value" line per signed header, in the order of
// the headers parameter, joined by "\n".
func rebuildSigningString(t testing.TB, r *http.Request, headers string) string {
	t.Helper()
	var out []string
	for _, name := range strings.Split(headers, " ") {
		var value string
		switch name {
		case "(request-target)":
			method := r.Method
			if method == "" {
				method = http.MethodGet // what net/http sends for an empty method
			}
			value = strings.ToLower(method) + " " + r.URL.RequestURI()
		case "host":
			value = r.Host
			if value == "" {
				value = r.URL.Host
			}
		default:
			values := r.Header.Values(name)
			if len(values) != 1 {
				t.Fatalf("signed header %q has %d values on the request, want 1", name, len(values))
			}
			value = values[0]
		}
		out = append(out, name+": "+value)
	}
	return strings.Join(out, "\n")
}

// assertSigned checks the Authorization header of r against the contract,
// compares the signing string rebuilt from r with wantSigningString and
// verifies the signature over it with pub.
func assertSigned(t *testing.T, r *http.Request, pub *rsa.PublicKey, wantHeaders, wantSigningString string) {
	t.Helper()
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		t.Fatalf("request has %d Authorization headers, want 1", len(values))
	}
	auth, err := parseAuthorization(values[0])
	if err != nil {
		t.Fatalf("%v: %q", err, values[0])
	}
	if auth.version != "1" {
		t.Errorf("version = %q, want %q", auth.version, "1")
	}
	if auth.keyID != testKeyID {
		t.Errorf("keyId = %q, want %q", auth.keyID, testKeyID)
	}
	if auth.algorithm != "rsa-sha256" {
		t.Errorf("algorithm = %q, want %q", auth.algorithm, "rsa-sha256")
	}
	if auth.headers != wantHeaders {
		t.Errorf("headers = %q, want %q", auth.headers, wantHeaders)
	}
	if got := rebuildSigningString(t, r, auth.headers); got != wantSigningString {
		t.Errorf("signing string rebuilt from the request:\n%s\nwant:\n%s", got, wantSigningString)
	}
	if err := verifySignature(pub, wantSigningString, auth.signature); err != nil {
		t.Errorf("signature does not verify over the expected signing string: %v\n%s", err, wantSigningString)
	}
	// The verification above must be able to fail.
	if err := verifySignature(pub, wantSigningString+" ", auth.signature); err == nil {
		t.Errorf("signature also verifies over a different signing string")
	}
}

func assertNoHeader(t *testing.T, r *http.Request, names ...string) {
	t.Helper()
	for _, name := range names {
		if values := r.Header.Values(name); len(values) != 0 {
			t.Errorf("request has header %s = %q, want none", name, values)
		}
	}
}

// leakTokens lists the strings that must never appear in an error or in
// formatted output for c: the identifiers and every line of the key.
func leakTokens(c Credentials) []string {
	tokens := []string{"exampleuniqueid", "leakmarker", "12:34:56", "-----", "BEGIN"}
	for _, v := range []string{c.TenancyOCID, c.UserOCID, c.Fingerprint} {
		if len(strings.TrimSpace(v)) >= 8 {
			tokens = append(tokens, v)
		}
	}
	for _, line := range strings.Split(string(c.PrivateKeyPEM), "\n") {
		if line = strings.TrimSpace(line); len(line) >= 16 {
			tokens = append(tokens, line)
		}
	}
	return tokens
}

// keyTokens lists the numbers of key in the forms fmt would print them.
func keyTokens(key *rsa.PrivateKey) []string {
	var tokens []string
	for _, n := range append([]interface{ Text(int) string }{key.N, key.D}, key.Primes[0], key.Primes[1]) {
		tokens = append(tokens, n.Text(10), n.Text(16), strings.ToUpper(n.Text(16)))
	}
	return tokens
}

func assertNoLeak(t *testing.T, what, text string, tokens []string) {
	t.Helper()
	for _, token := range tokens {
		if strings.Contains(text, token) {
			t.Errorf("%s contains %q: %q", what, token, text)
		}
	}
}

func TestSignGET(t *testing.T) {
	s := newTestSigner(t)
	r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics?compartmentId=ocid1.compartment.oc1..exampleuniqueid&limit=1000", nil)

	if err := s.Sign(r, nil); err != nil {
		t.Fatalf("Sign: %v", err)
	}

	if got := r.Header.Get("Date"); got != testDate {
		t.Errorf("Date = %q, want %q", got, testDate)
	}
	const wantPrefix = `Signature version="1",keyId="ocid1.tenancy.oc1..exampleuniqueid/ocid1.user.oc1..exampleuniqueid/12:34:56:78:90:ab:cd:ef:12:34:56:78:90:ab:cd:ef",algorithm="rsa-sha256",headers="date (request-target) host",signature="`
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, wantPrefix) || !strings.HasSuffix(auth, `"`) {
		t.Errorf("Authorization = %q, want prefix %q and a closing quote", auth, wantPrefix)
	}
	assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines(
		"date: Thu, 17 Dec 2026 04:05:06 GMT",
		"(request-target): get /20180401/metrics?compartmentId=ocid1.compartment.oc1..exampleuniqueid&limit=1000",
		"host: telemetry.ap-seoul-1.oraclecloud.com",
	))
	assertNoHeader(t, r, "Content-Length", "Content-Type", "X-Content-SHA256")
	if r.ContentLength != 0 {
		t.Errorf("ContentLength = %d, want 0", r.ContentLength)
	}
}

func TestSignPOSTWithJSONBody(t *testing.T) {
	body := []byte(summarizeBody)
	wantSigningString := lines(
		"date: Thu, 17 Dec 2026 04:05:06 GMT",
		"(request-target): post /20180401/metrics/actions/summarizeMetricsData?compartmentId=ocid1.compartment.oc1..exampleuniqueid&compartmentIdInSubtree=false",
		"host: telemetry.ap-seoul-1.oraclecloud.com",
		"content-length: 136",
		"content-type: application/json",
		"x-content-sha256: I8t9+O7lnCv6XwUBPp22gmPJwzMgcQw/8KflT37tV0Y=",
	)

	t.Run("signs the body headers in the contract order", func(t *testing.T) {
		s := newTestSigner(t)
		r := newRequest(t, http.MethodPost, testEndpoint+summarizeTarget, body)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")

		if err := s.Sign(r, body); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		if got, want := r.Header.Get("X-Content-SHA256"), sha256Base64(body); got != want {
			t.Errorf("X-Content-SHA256 = %q, want base64(sha256(body)) = %q", got, want)
		}
		if got := r.Header.Get("X-Content-SHA256"); got != summarizeBodySHA256 {
			t.Errorf("X-Content-SHA256 = %q, want the reference digest %q", got, summarizeBodySHA256)
		}
		if got, want := r.Header.Get("Content-Length"), strconv.Itoa(len(body)); got != want {
			t.Errorf("Content-Length = %q, want len(body) = %q", got, want)
		}
		if r.ContentLength != int64(len(body)) {
			t.Errorf("ContentLength = %d, want %d", r.ContentLength, len(body))
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q, want it untouched", got)
		}
		if string(body) != summarizeBody {
			t.Errorf("Sign changed the body")
		}
		assertSigned(t, r, &testKey(t).PublicKey, headersWithBody, wantSigningString)
	})

	t.Run("defaults the content type and replaces a stale length", func(t *testing.T) {
		s := newTestSigner(t)
		r := newRequest(t, http.MethodPost, testEndpoint+summarizeTarget, body)
		r.Header.Set("Content-Length", "1")
		r.ContentLength = 1

		if err := s.Sign(r, body); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want the application/json default", got)
		}
		if got := r.Header.Get("Content-Length"); got != summarizeBodyLength {
			t.Errorf("Content-Length = %q, want %q", got, summarizeBodyLength)
		}
		if r.ContentLength != 136 {
			t.Errorf("ContentLength = %d, want 136", r.ContentLength)
		}
		assertSigned(t, r, &testKey(t).PublicKey, headersWithBody, wantSigningString)
	})

	t.Run("keeps and signs the content type of the caller", func(t *testing.T) {
		s := newTestSigner(t)
		r := newRequest(t, http.MethodPost, testEndpoint+listTarget, []byte(listBody))
		r.Header.Set("Content-Type", "application/json; charset=utf-8")

		if err := s.Sign(r, []byte(listBody)); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		if got := r.Header.Get("Content-Type"); got != "application/json; charset=utf-8" {
			t.Errorf("Content-Type = %q, want it kept", got)
		}
		assertSigned(t, r, &testKey(t).PublicKey, headersWithBody, lines(
			testDateLine,
			"(request-target): post /20180401/metrics/actions/listMetrics?compartmentId=ocid1.compartment.oc1..exampleuniqueid&compartmentIdInSubtree=false&limit=1000",
			testHostLine,
			"content-length: 32",
			"content-type: application/json; charset=utf-8",
			"x-content-sha256: 46leovXvNycE1srzIWigb8Xm4Sh/kuQ/tI5lua+FyuE=",
		))
	})
}

// Sign documents that a nil body is the empty body: a POST without a body
// still carries and signs the three body headers.
func TestSignPOSTWithoutBody(t *testing.T) {
	for name, body := range map[string][]byte{"nil body": nil, "empty body": {}} {
		t.Run(name, func(t *testing.T) {
			s := newTestSigner(t)
			r := newRequest(t, http.MethodPost, testEndpoint+listTarget, nil)

			if err := s.Sign(r, body); err != nil {
				t.Fatalf("Sign: %v", err)
			}

			if got := r.Header.Get("Content-Length"); got != "0" {
				t.Errorf("Content-Length = %q, want %q", got, "0")
			}
			if r.ContentLength != 0 {
				t.Errorf("ContentLength = %d, want 0", r.ContentLength)
			}
			if got := r.Header.Get("X-Content-SHA256"); got != emptyBodySHA256 {
				t.Errorf("X-Content-SHA256 = %q, want the digest of the empty body %q", got, emptyBodySHA256)
			}
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want the application/json default", got)
			}
			assertSigned(t, r, &testKey(t).PublicKey, headersWithBody, lines(
				testDateLine,
				"(request-target): post /20180401/metrics/actions/listMetrics?compartmentId=ocid1.compartment.oc1..exampleuniqueid&compartmentIdInSubtree=false&limit=1000",
				testHostLine,
				"content-length: 0",
				"content-type: application/json",
				"x-content-sha256: 47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=",
			))
		})
	}
}

// The request target is signed byte for byte as net/http sends it: nothing is
// decoded, re-encoded, reordered or lowercased apart from the method.
func TestSignRequestTargetAsSent(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		url        string
		wantTarget string
	}{
		{
			name:       "percent-encoded colon, space and slash in the query",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics?availabilityDomain=Pjwf%3A%20PHX-AD-1&compartmentId=ocid1.compartment.oc1..exampleuniqueid&name=a%2Fb",
			wantTarget: "get /20180401/metrics?availabilityDomain=Pjwf%3A%20PHX-AD-1&compartmentId=ocid1.compartment.oc1..exampleuniqueid&name=a%2Fb",
		},
		{
			name:       "plus, encoded plus and encoded brackets",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics?query=CpuUtilization%5B5m%5D.mean()+%2B+1",
			wantTarget: "get /20180401/metrics?query=CpuUtilization%5B5m%5D.mean()+%2B+1",
		},
		{
			name:       "lowercase hex escapes are not rewritten",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics?page=a%3ab%2fc",
			wantTarget: "get /20180401/metrics?page=a%3ab%2fc",
		},
		{
			name:       "encoded ampersand and equals signs inside a page token",
			method:     http.MethodPost,
			url:        testEndpoint + "/20180401/metrics/actions/listMetrics?limit=1000&page=tok%26en%3D%3D",
			wantTarget: "post /20180401/metrics/actions/listMetrics?limit=1000&page=tok%26en%3D%3D",
		},
		{
			name:       "parameters keep their order and repetition",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics?z=1&a=2&z=3&empty=&flag",
			wantTarget: "get /20180401/metrics?z=1&a=2&z=3&empty=&flag",
		},
		{
			name:       "encoded multi-byte characters",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics?displayName=%ED%85%8C%EC%8A%A4%ED%8A%B8",
			wantTarget: "get /20180401/metrics?displayName=%ED%85%8C%EC%8A%A4%ED%8A%B8",
		},
		{
			name:       "encoded slash and space in the path",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics/a%2Fb/c%20d",
			wantTarget: "get /20180401/metrics/a%2Fb/c%20d",
		},
		{
			name:       "upper case in the path and the query is kept",
			method:     http.MethodDelete,
			url:        testEndpoint + "/20180401/Metrics/ABC?Name=Value",
			wantTarget: "delete /20180401/Metrics/ABC?Name=Value",
		},
		{
			name:       "empty path is a slash",
			method:     http.MethodGet,
			url:        testEndpoint,
			wantTarget: "get /",
		},
		{
			name:       "empty path with a query",
			method:     http.MethodGet,
			url:        testEndpoint + "?limit=1",
			wantTarget: "get /?limit=1",
		},
		{
			name:       "question mark without a query is kept",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics?",
			wantTarget: "get /20180401/metrics?",
		},
		{
			name:       "fragment is not sent and not signed",
			method:     http.MethodGet,
			url:        testEndpoint + "/20180401/metrics?limit=1#section",
			wantTarget: "get /20180401/metrics?limit=1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSigner(t)
			r := newRequest(t, tc.method, tc.url, nil)
			before := r.URL.String()

			if err := s.Sign(r, nil); err != nil {
				t.Fatalf("Sign: %v", err)
			}

			if after := r.URL.String(); after != before {
				t.Errorf("Sign changed the URL from %q to %q", before, after)
			}
			wantHeaders := headersNoBody
			want := []string{testDateLine, "(request-target): " + tc.wantTarget, testHostLine}
			if tc.method == http.MethodPost {
				wantHeaders = headersWithBody
				want = append(want, "content-length: 0", "content-type: application/json", "x-content-sha256: "+emptyBodySHA256)
			}
			assertSigned(t, r, &testKey(t).PublicKey, wantHeaders, lines(want...))
		})
	}
}

func TestSignMethods(t *testing.T) {
	cases := []struct {
		method     string
		wantMethod string
		wantBody   bool
	}{
		{http.MethodGet, "get", false},
		{http.MethodHead, "head", false},
		{http.MethodDelete, "delete", false},
		{"", "get", false},
		{http.MethodPost, "post", true},
		{http.MethodPut, "put", true},
		{http.MethodPatch, "patch", true},
	}
	for _, tc := range cases {
		t.Run("method "+strconv.Quote(tc.method), func(t *testing.T) {
			s := newTestSigner(t)
			var body []byte
			if tc.wantBody {
				body = []byte(listBody)
			}
			r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics/Example", body)
			r.Method = tc.method

			if err := s.Sign(r, body); err != nil {
				t.Fatalf("Sign: %v", err)
			}

			wantHeaders := headersNoBody
			want := []string{testDateLine, "(request-target): " + tc.wantMethod + " /20180401/metrics/Example", testHostLine}
			if tc.wantBody {
				wantHeaders = headersWithBody
				want = append(want, "content-length: 32", "content-type: application/json", "x-content-sha256: "+listBodySHA256)
			} else {
				assertNoHeader(t, r, "Content-Length", "Content-Type", "X-Content-SHA256")
			}
			assertSigned(t, r, &testKey(t).PublicKey, wantHeaders, lines(want...))
		})
	}
}

func TestSignDate(t *testing.T) {
	t.Run("formats the clock as RFC 7231 GMT whatever its zone", func(t *testing.T) {
		s := newTestSigner(t)
		s.now = func() time.Time { return testClock.In(time.FixedZone("UTC+9", 9*60*60)) }
		r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil)

		if err := s.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		if got := r.Header.Get("Date"); got != "Thu, 17 Dec 2026 04:05:06 GMT" {
			t.Errorf("Date = %q, want %q", got, "Thu, 17 Dec 2026 04:05:06 GMT")
		}
		assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines(testDateLine, "(request-target): get /20180401/metrics", testHostLine))
	})

	t.Run("keeps and signs a Date header that is already set", func(t *testing.T) {
		s := newTestSigner(t)
		r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil)
		r.Header.Set("Date", "Wed, 16 Dec 2026 23:59:59 GMT")

		if err := s.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		if got := r.Header.Values("Date"); len(got) != 1 || got[0] != "Wed, 16 Dec 2026 23:59:59 GMT" {
			t.Errorf("Date = %q, want the caller's value once", got)
		}
		assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines("date: Wed, 16 Dec 2026 23:59:59 GMT", "(request-target): get /20180401/metrics", testHostLine))
	})

	t.Run("a signer from New uses the current time", func(t *testing.T) {
		s, err := New(testCredentials(t))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil)
		before := time.Now().Add(-2 * time.Second)

		if err := s.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		date := r.Header.Get("Date")
		if !strings.HasSuffix(date, " GMT") {
			t.Errorf("Date = %q, want a GMT date", date)
		}
		got, err := time.Parse(http.TimeFormat, date)
		if err != nil {
			t.Fatalf("Date = %q is not RFC 7231: %v", date, err)
		}
		if after := time.Now().Add(2 * time.Second); got.Before(before) || got.After(after) {
			t.Errorf("Date = %q, want a time between %v and %v", date, before, after)
		}
		assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines("date: "+date, "(request-target): get /20180401/metrics", testHostLine))
	})
}

func TestSignHost(t *testing.T) {
	t.Run("port in the URL is part of the host", func(t *testing.T) {
		s := newTestSigner(t)
		r := newRequest(t, http.MethodGet, "https://telemetry.ap-seoul-1.oraclecloud.com:8443/20180401/metrics", nil)

		if err := s.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines(testDateLine, "(request-target): get /20180401/metrics", "host: telemetry.ap-seoul-1.oraclecloud.com:8443"))
	})

	t.Run("Request.Host wins because net/http sends it", func(t *testing.T) {
		s := newTestSigner(t)
		r := newRequest(t, http.MethodGet, "https://127.0.0.1:8443/20180401/metrics", nil)
		r.Host = "telemetry.ap-seoul-1.oraclecloud.com"

		if err := s.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines(testDateLine, "(request-target): get /20180401/metrics", testHostLine))
	})

	t.Run("a request without a header map gets one", func(t *testing.T) {
		s := newTestSigner(t)
		u, err := url.Parse(testEndpoint + "/20180401/metrics")
		if err != nil {
			t.Fatal(err)
		}
		r := &http.Request{Method: http.MethodGet, URL: u}

		if err := s.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines(testDateLine, "(request-target): get /20180401/metrics", testHostLine))
	})
}

// Signing is deterministic, so signing a request again (same Date) gives the
// same header instead of stacking a second one.
func TestSignTwiceGivesTheSameHeader(t *testing.T) {
	s := newTestSigner(t)
	body := []byte(summarizeBody)
	r := newRequest(t, http.MethodPost, testEndpoint+summarizeTarget, body)

	if err := s.Sign(r, body); err != nil {
		t.Fatalf("first Sign: %v", err)
	}
	first := r.Header.Get("Authorization")
	s.now = func() time.Time { return testClock.Add(time.Hour) }
	if err := s.Sign(r, body); err != nil {
		t.Fatalf("second Sign: %v", err)
	}

	if got := r.Header.Values("Authorization"); len(got) != 1 || got[0] != first {
		t.Errorf("Authorization after the second Sign = %q, want the first value once", got)
	}
	if got := r.Header.Values("Date"); len(got) != 1 || got[0] != testDate {
		t.Errorf("Date after the second Sign = %q, want %q once", got, testDate)
	}
}

func TestSignRejectsInvalidRequests(t *testing.T) {
	tokens := leakTokens(testCredentials(t))
	parsed := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	cases := []struct {
		name    string
		request func() *http.Request
		body    []byte
		wantErr string
	}{
		{
			name:    "nil request",
			request: func() *http.Request { return nil },
			wantErr: "request and request URL are required",
		},
		{
			name:    "request without a URL",
			request: func() *http.Request { return &http.Request{Method: http.MethodGet, Header: http.Header{}} },
			wantErr: "request and request URL are required",
		},
		{
			name: "request without a host",
			request: func() *http.Request {
				return &http.Request{Method: http.MethodGet, URL: parsed("/20180401/metrics"), Header: http.Header{}}
			},
			wantErr: "request has no host",
		},
		{
			name:    "GET with a body",
			request: func() *http.Request { return newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil) },
			body:    []byte(listBody),
			wantErr: "a GET request cannot carry a signed body",
		},
		{
			name:    "DELETE with a body",
			request: func() *http.Request { return newRequest(t, http.MethodDelete, testEndpoint+"/20180401/metrics", nil) },
			body:    []byte(listBody),
			wantErr: "a DELETE request cannot carry a signed body",
		},
		{
			name: "line break in the Date header",
			request: func() *http.Request {
				r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil)
				r.Header["Date"] = []string{"Thu, 17 Dec 2026 04:05:06 GMT\nhost: other.example.com"}
				return r
			},
			wantErr: "date contains a line break",
		},
		{
			name: "carriage return in the Content-Type header",
			request: func() *http.Request {
				r := newRequest(t, http.MethodPost, testEndpoint+listTarget, []byte(listBody))
				r.Header["Content-Type"] = []string{"application/json\rx-content-sha256: forged"}
				return r
			},
			body:    []byte(listBody),
			wantErr: "content-type contains a line break",
		},
		{
			name: "line break in the host",
			request: func() *http.Request {
				r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil)
				r.Host = "telemetry.ap-seoul-1.oraclecloud.com\ndate: forged"
				return r
			},
			wantErr: "host contains a line break",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSigner(t)
			r := tc.request()
			var dateBefore []string
			if r != nil {
				dateBefore = r.Header.Values("Date")
			}

			err := s.Sign(r, tc.body)

			if err == nil {
				t.Fatalf("Sign succeeded, want an error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tc.wantErr)
			}
			assertNoLeak(t, "Sign error", err.Error(), tokens)
			if r == nil {
				return
			}
			// A request that was not signed is left as it was.
			assertNoHeader(t, r, "Authorization", "X-Content-SHA256")
			if got := r.Header.Values("Date"); len(got) != len(dateBefore) {
				t.Errorf("Date after the failed Sign = %q, want %q", got, dateBefore)
			}
		})
	}
}

// verifyAsServer does what the receiving gateway does: it takes the method,
// request target, host and headers that arrived on the wire, requires the
// signed header list of the contract, checks the body against the body
// headers and verifies the signature.
func verifyAsServer(r *http.Request, body []byte, pub *rsa.PublicKey) error {
	auth, err := parseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	if auth.version != "1" || auth.keyID != testKeyID || auth.algorithm != "rsa-sha256" {
		return fmt.Errorf("unexpected version %q, keyId %q or algorithm %q", auth.version, auth.keyID, auth.algorithm)
	}
	wantHeaders := headersNoBody
	hasBody := r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch
	if hasBody {
		wantHeaders = headersWithBody
	}
	if auth.headers != wantHeaders {
		return fmt.Errorf("signed headers %q, want %q", auth.headers, wantHeaders)
	}
	var signed []string
	for _, name := range strings.Split(auth.headers, " ") {
		var value string
		switch name {
		case "(request-target)":
			value = strings.ToLower(r.Method) + " " + r.RequestURI
		case "host":
			value = r.Host
		default:
			values := r.Header.Values(name)
			if len(values) != 1 {
				return fmt.Errorf("header %s arrived %d times, want once", name, len(values))
			}
			value = values[0]
		}
		signed = append(signed, name+": "+value)
	}
	if hasBody {
		if got, want := r.Header.Get("X-Content-SHA256"), sha256Base64(body); got != want {
			return fmt.Errorf("x-content-sha256 %q does not match the received body (%q)", got, want)
		}
		if got, want := r.Header.Get("Content-Length"), strconv.Itoa(len(body)); got != want {
			return fmt.Errorf("content-length %q does not match the received body (%q)", got, want)
		}
	}
	if _, err := time.Parse(http.TimeFormat, r.Header.Get("Date")); err != nil {
		return fmt.Errorf("date is not RFC 7231: %w", err)
	}
	if err := verifySignature(pub, strings.Join(signed, "\n"), auth.signature); err != nil {
		return fmt.Errorf("%w over:\n%s", err, strings.Join(signed, "\n"))
	}
	return nil
}

// The requests go through a real net/http client and server, so the signature
// is checked against the bytes that were actually sent.
func TestSignedRequestsVerifyOnTheWire(t *testing.T) {
	pub := &testKey(t).PublicKey
	var (
		mu      sync.Mutex
		targets []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		targets = append(targets, r.RequestURI)
		mu.Unlock()
		if err := verifyAsServer(r, body, pub); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	send := func(t *testing.T, r *http.Request) (status int, message, target string) {
		t.Helper()
		mu.Lock()
		targets = nil
		mu.Unlock()
		resp, err := server.Client().Do(r)
		if err != nil {
			t.Fatalf("send the request: %v", err)
		}
		defer resp.Body.Close()
		text, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read the response: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(targets) != 1 {
			t.Fatalf("server saw %d requests, want 1", len(targets))
		}
		return resp.StatusCode, strings.TrimSpace(string(text)), targets[0]
	}

	cases := []struct {
		name       string
		method     string
		target     string
		opaque     bool // send the target through URL.Opaque
		body       []byte
		wantTarget string
	}{
		{name: "GET with encoded query characters", method: http.MethodGet, target: "/20180401/metrics?availabilityDomain=Pjwf%3A%20PHX-AD-1&name=a%2Fb+c&page=x%3d%3d"},
		{name: "GET with an encoded path", method: http.MethodGet, target: "/20180401/metrics/a%2Fb/c%20d?limit=1"},
		{name: "GET with a question mark and no query", method: http.MethodGet, target: "/20180401/metrics?"},
		{name: "GET without a path", method: http.MethodGet, target: "", wantTarget: "/"},
		{name: "GET with an opaque URL", method: http.MethodGet, target: "/20180401/metrics/a%2Fb", opaque: true},
		{name: "DELETE", method: http.MethodDelete, target: "/20180401/alarms/Example"},
		{name: "POST with a JSON body", method: http.MethodPost, target: summarizeTarget, body: []byte(summarizeBody)},
		{name: "POST without a body", method: http.MethodPost, target: listTarget},
		{name: "POST with a large body", method: http.MethodPost, target: summarizeTarget, body: bytes.Repeat([]byte(`{"k":"v"} `), 20000)},
		{name: "PUT with a body", method: http.MethodPut, target: "/20180401/alarms/Example", body: []byte(listBody)},
		{name: "PATCH with a body", method: http.MethodPatch, target: "/20180401/alarms/Example", body: []byte(listBody)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSigner(t)
			r := newRequest(t, tc.method, server.URL+tc.target, tc.body)
			if tc.opaque {
				r.URL = &url.URL{Scheme: r.URL.Scheme, Host: r.URL.Host, Opaque: tc.target}
			}
			if err := s.Sign(r, tc.body); err != nil {
				t.Fatalf("Sign: %v", err)
			}

			status, message, target := send(t, r)

			wantTarget := tc.wantTarget
			if wantTarget == "" {
				wantTarget = tc.target
			}
			if target != wantTarget {
				t.Errorf("server received the target %q, want %q", target, wantTarget)
			}
			if status != http.StatusNoContent {
				t.Errorf("server answered %d, want 204: %s", status, message)
			}
		})
	}

	// The server must reject what the signature does not cover, otherwise the
	// cases above prove nothing.
	t.Run("a query changed after signing is rejected", func(t *testing.T) {
		s := newTestSigner(t)
		r := newRequest(t, http.MethodGet, server.URL+"/20180401/metrics?limit=1", nil)
		if err := s.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}
		r.URL.RawQuery = "limit=1000"

		if status, message, _ := send(t, r); status != http.StatusUnauthorized {
			t.Errorf("server answered %d, want 401: %s", status, message)
		}
	})

	t.Run("a body changed after signing is rejected", func(t *testing.T) {
		s := newTestSigner(t)
		body := []byte(listBody)
		r := newRequest(t, http.MethodPost, server.URL+listTarget, body)
		if err := s.Sign(r, body); err != nil {
			t.Fatalf("Sign: %v", err)
		}
		r.Body = io.NopCloser(strings.NewReader(strings.Replace(listBody, "computeagent", "blockstorage", 1)))
		r.GetBody = nil

		if status, message, _ := send(t, r); status != http.StatusUnauthorized {
			t.Errorf("server answered %d, want 401: %s", status, message)
		}
	})

	t.Run("a signature from another key is rejected", func(t *testing.T) {
		c := testCredentials(t)
		c.PrivateKeyPEM = pkcs1PEM(generateRSA(t, 2048))
		other, err := New(c)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		r := newRequest(t, http.MethodGet, server.URL+"/20180401/metrics?limit=1", nil)
		if err := other.Sign(r, nil); err != nil {
			t.Fatalf("Sign: %v", err)
		}

		if status, message, _ := send(t, r); status != http.StatusUnauthorized {
			t.Errorf("server answered %d, want 401: %s", status, message)
		}
	})
}

// A second implementation (the openssl command) verifies the signature, so a
// mistake shared by crypto/rsa signing and verification cannot hide.
func TestSignatureVerifiesWithOpenSSL(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl is not installed")
	}
	key := testKey(t)
	s := newTestSigner(t)
	body := []byte(summarizeBody)
	r := newRequest(t, http.MethodPost, testEndpoint+summarizeTarget, body)
	if err := s.Sign(r, body); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	auth, err := parseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := base64.StdEncoding.DecodeString(auth.signature)
	if err != nil {
		t.Fatalf("signature is not standard base64: %v", err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal the public key: %v", err)
	}
	signingString := lines(
		testDateLine,
		"(request-target): post "+summarizeTarget,
		testHostLine,
		"content-length: 136",
		"content-type: application/json",
		"x-content-sha256: "+summarizeBodySHA256,
	)
	dir := t.TempDir()
	files := map[string][]byte{
		"public.pem":    pemBlock("PUBLIC KEY", publicDER),
		"signature.bin": signature,
		"signing.txt":   []byte(signingString),
		"other.txt":     []byte(signingString + "\n"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	verify := func(message string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, openssl, "dgst", "-sha256", "-verify", "public.pem", "-signature", "signature.bin", message)
		cmd.Dir = dir
		return cmd.CombinedOutput()
	}

	if out, err := verify("signing.txt"); err != nil || !strings.Contains(string(out), "Verified OK") {
		t.Errorf("openssl did not verify the signature: %v: %s", err, out)
	}
	if out, err := verify("other.txt"); err == nil {
		t.Errorf("openssl verified the signature over a different string: %s", out)
	}
}

func TestNewAcceptsSupportedKeyEncodings(t *testing.T) {
	key := testKey(t)
	pkcs1 := pkcs1PEM(key)
	pkcs8 := pkcs8PEM(t, key)
	cases := []struct {
		name string
		pem  []byte
	}{
		{"PKCS#1 block", pkcs1},
		{"PKCS#8 block", pkcs8},
		{"label line after the block", append(append([]byte{}, pkcs8...), "OCI_API_KEY\n"...)},
		{"CRLF line endings", bytes.ReplaceAll(pkcs8, []byte("\n"), []byte("\r\n"))},
		{"blank lines around the block", []byte("\n\n" + string(pkcs1) + "\n\n")},
		{"no newline at the end", bytes.TrimRight(pkcs8, "\n")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testCredentials(t)
			c.PrivateKeyPEM = tc.pem

			s, err := New(c)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil)
			r.Header.Set("Date", testDate)
			if err := s.Sign(r, nil); err != nil {
				t.Fatalf("Sign: %v", err)
			}

			assertSigned(t, r, &key.PublicKey, headersNoBody, lines(testDateLine, "(request-target): get /20180401/metrics", testHostLine))
		})
	}
}

func TestNewRejectsMissingOrUnsafeFields(t *testing.T) {
	type edit func(c *Credentials)
	cases := []struct {
		name    string
		edit    edit
		wantErr string
	}{
		{"empty tenancy OCID", func(c *Credentials) { c.TenancyOCID = "" }, "ocisign: tenancy OCID is required"},
		{"blank tenancy OCID", func(c *Credentials) { c.TenancyOCID = " \t" }, "ocisign: tenancy OCID is required"},
		{"empty user OCID", func(c *Credentials) { c.UserOCID = "" }, "ocisign: user OCID is required"},
		{"blank user OCID", func(c *Credentials) { c.UserOCID = "\n" }, "ocisign: user OCID is required"},
		{"empty fingerprint", func(c *Credentials) { c.Fingerprint = "" }, "ocisign: key fingerprint is required"},
		{"blank fingerprint", func(c *Credentials) { c.Fingerprint = "  " }, "ocisign: key fingerprint is required"},
		{"nil private key", func(c *Credentials) { c.PrivateKeyPEM = nil }, "ocisign: private key is required"},
		{"blank private key", func(c *Credentials) { c.PrivateKeyPEM = []byte(" \n\t\n") }, "ocisign: private key is required"},
		{"zero value", func(c *Credentials) { *c = Credentials{} }, "ocisign: tenancy OCID is required"},
	}
	// A character that would change the meaning of keyId="<tenancy>/<user>/<fingerprint>".
	unsafe := map[string]string{
		"space": " ", "tab": "\t", "line feed": "\n", "carriage return": "\r", "NUL": "\x00",
		"double quote": `"`, "slash": "/", "backslash": `\`, "DEL": "\x7f", "non-ASCII letter": "é",
	}
	for label, ch := range unsafe {
		bad := "ocid1.leakmarker" + ch + "tail"
		cases = append(cases,
			struct {
				name    string
				edit    edit
				wantErr string
			}{label + " in the tenancy OCID", func(c *Credentials) { c.TenancyOCID = bad }, "ocisign: tenancy OCID contains a character that is not allowed"},
			struct {
				name    string
				edit    edit
				wantErr string
			}{label + " in the user OCID", func(c *Credentials) { c.UserOCID = bad }, "ocisign: user OCID contains a character that is not allowed"},
			struct {
				name    string
				edit    edit
				wantErr string
			}{label + " in the fingerprint", func(c *Credentials) { c.Fingerprint = bad }, "ocisign: key fingerprint contains a character that is not allowed"},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testCredentials(t)
			tokens := leakTokens(c)
			tc.edit(&c)
			tokens = append(tokens, leakTokens(c)...)

			s, err := New(c)

			if err == nil {
				t.Fatalf("New succeeded, want an error containing %q", tc.wantErr)
			}
			if s != nil {
				t.Errorf("New returned a signer together with an error")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tc.wantErr)
			}
			assertNoLeak(t, "New error", err.Error(), tokens)
		})
	}
}

func TestNewRejectsUnusableKeys(t *testing.T) {
	key := testKey(t)
	weak := generateRSA(t, 1024)
	almost := generateRSA(t, 2047)
	if got := almost.N.BitLen(); got != 2047 {
		t.Fatalf("generated a %d-bit key, want 2047", got)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate an ECDSA key: %v", err)
	}
	ecDER, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatalf("marshal the ECDSA key: %v", err)
	}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate an Ed25519 key: %v", err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal the public key: %v", err)
	}
	pkcs1DER := x509.MarshalPKCS1PrivateKey(key)
	pkcs8 := pkcs8PEM(t, key)
	// The shapes OpenSSL writes for a key protected by a passphrase. The
	// payload is random: New has to refuse before it looks at it.
	legacyEncrypted := func(headers map[string]string) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Headers: headers, Bytes: randomBytes(t, 1232)})
	}

	const (
		errWeak        = "ocisign: RSA private key is smaller than 2048 bits"
		errEncrypted   = "ocisign: private key is encrypted; a key protected by a passphrase is not supported"
		errNotRSA      = "ocisign: private key is not an RSA key"
		errNotPEM      = "ocisign: private key is not PEM encoded"
		errBadPKCS1    = "ocisign: private key is not a valid PKCS#1 RSA key"
		errBadPKCS8    = "ocisign: private key is not a valid PKCS#8 key"
		errUnsupported = "ocisign: unsupported PEM block"
	)
	cases := []struct {
		name    string
		pem     []byte
		wantErr string
		wantIs  error
	}{
		{name: "1024-bit key in PKCS#1", pem: pkcs1PEM(weak), wantErr: errWeak},
		{name: "1024-bit key in PKCS#8", pem: pkcs8PEM(t, weak), wantErr: errWeak},
		{name: "2047-bit key", pem: pkcs8PEM(t, almost), wantErr: errWeak},

		{name: "PKCS#1 key with a passphrase", wantErr: errEncrypted, wantIs: errEncryptedKey,
			pem: legacyEncrypted(map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-256-CBC,0123456789ABCDEF0123456789ABCDEF"})},
		{name: "DEK-Info header alone", wantErr: errEncrypted, wantIs: errEncryptedKey,
			pem: legacyEncrypted(map[string]string{"DEK-Info": "DES-EDE3-CBC,0123456789ABCDEF"})},
		{name: "Proc-Type header alone", wantErr: errEncrypted, wantIs: errEncryptedKey,
			pem: legacyEncrypted(map[string]string{"Proc-Type": "4,encrypted"})},
		{name: "PKCS#8 key with a passphrase", wantErr: errEncrypted, wantIs: errEncryptedKey,
			pem: pemBlock("ENCRYPTED PRIVATE KEY", randomBytes(t, 1329))},

		{name: "text that is not PEM", pem: []byte("leakmarker: this file holds no key at all\n"), wantErr: errNotPEM},
		{name: "base64 without PEM armor", pem: []byte(base64.StdEncoding.EncodeToString(pkcs1DER)), wantErr: errNotPEM},
		{name: "PEM block cut off before its end line", pem: pkcs8[:len(pkcs8)/2], wantErr: errNotPEM},
		{name: "random bytes in an RSA PRIVATE KEY block", pem: pemBlock("RSA PRIVATE KEY", randomBytes(t, 1190)), wantErr: errBadPKCS1},
		{name: "random bytes in a PRIVATE KEY block", pem: pemBlock("PRIVATE KEY", randomBytes(t, 1216)), wantErr: errBadPKCS8},
		{name: "truncated PKCS#1 key", pem: pemBlock("RSA PRIVATE KEY", pkcs1DER[:len(pkcs1DER)/2]), wantErr: errBadPKCS1},
		{name: "PKCS#8 key under the PKCS#1 label", pem: pemBlock("RSA PRIVATE KEY", pkcs8DER(t, key)), wantErr: errBadPKCS1},
		{name: "PKCS#1 key under the PKCS#8 label", pem: pemBlock("PRIVATE KEY", pkcs1DER), wantErr: errBadPKCS8},
		{name: "public key block", pem: pemBlock("PUBLIC KEY", publicDER), wantErr: errUnsupported},
		{name: "certificate block", pem: pemBlock("CERTIFICATE", randomBytes(t, 900)), wantErr: errUnsupported},

		{name: "ECDSA key in PKCS#8", pem: pkcs8PEM(t, ecKey), wantErr: errNotRSA, wantIs: errNotRSAKey},
		{name: "ECDSA key in an EC PRIVATE KEY block", pem: pemBlock("EC PRIVATE KEY", ecDER), wantErr: errNotRSA, wantIs: errNotRSAKey},
		{name: "Ed25519 key in PKCS#8", pem: pkcs8PEM(t, edKey), wantErr: errNotRSA, wantIs: errNotRSAKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testCredentials(t)
			c.PrivateKeyPEM = tc.pem

			s, err := New(c)

			if err == nil {
				t.Fatalf("New succeeded, want the error %q", tc.wantErr)
			}
			if s != nil {
				t.Errorf("New returned a signer together with an error")
			}
			if !strings.HasPrefix(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to start with %q", err, tc.wantErr)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("error = %q, want errors.Is(%q)", err, tc.wantIs)
			}
			assertNoLeak(t, "New error", err.Error(), leakTokens(c))
		})
	}
}

func TestFormattingIsRedacted(t *testing.T) {
	key := testKey(t)
	c := testCredentials(t)
	s := newTestSigner(t)
	tokens := append(leakTokens(c), keyTokens(key)...)
	tokens = append(tokens, keyTokens(s.key)...)

	const redactedCredentials = "ocisign.Credentials(redacted)"
	const redactedSigner = "ocisign.signer(redacted)"
	for what, got := range map[string]string{
		"Credentials.String":    c.String(),
		"Credentials.GoString":  c.GoString(),
		"*Credentials.String":   (&c).String(),
		"*Credentials.GoString": (&c).GoString(),
	} {
		if got != redactedCredentials {
			t.Errorf("%s = %q, want %q", what, got, redactedCredentials)
		}
	}
	for what, got := range map[string]string{"signer.String": s.String(), "signer.GoString": s.GoString()} {
		if got != redactedSigner {
			t.Errorf("%s = %q, want %q", what, got, redactedSigner)
		}
	}

	type holder struct {
		Auth   Credentials
		Signer model.Signer
	}
	values := map[string]any{
		"Credentials":                c,
		"*Credentials":               &c,
		"*signer":                    s,
		"model.Signer":               model.Signer(s),
		"struct with both":           holder{Auth: c, Signer: s},
		"pointer to struct":          &holder{Auth: c, Signer: s},
		"slice of Credentials":       []Credentials{c},
		"map of Credentials":         map[string]Credentials{"auth": c},
		"error that formats them":    fmt.Errorf("auth %v with %v failed", c, s),
		"error that Go-formats them": fmt.Errorf("auth %#v with %#v failed", c, s),
	}
	for name, value := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			out := fmt.Sprintf(verb, value)
			if !strings.Contains(out, "redacted") {
				t.Errorf("%s formatted with %s = %q, want the redacted form", name, verb, out)
			}
			assertNoLeak(t, name+" formatted with "+verb, out, tokens)
		}
	}

	// The time attribute is dropped so that a clock reading cannot look like
	// a piece of the fingerprint.
	noTime := &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}
	var text, js bytes.Buffer
	slog.New(slog.NewTextHandler(&text, noTime)).Info("auth", "credentials", c, "pointer", &c, "signer", s)
	slog.New(slog.NewJSONHandler(&js, noTime)).Info("auth", "credentials", c, "pointer", &c, "signer", s)
	for name, out := range map[string]string{"slog text": text.String(), "slog JSON": js.String()} {
		if !strings.Contains(out, redactedCredentials) {
			t.Errorf("%s = %q, want %q in it", name, out, redactedCredentials)
		}
		assertNoLeak(t, name, out, tokens)
	}
}

// Sign is documented as safe for concurrent use of one signer. Run with -race.
func TestSignConcurrently(t *testing.T) {
	pub := &testKey(t).PublicKey
	s := newTestSigner(t)
	const workers, rounds = 8, 12

	failures := make(chan error, workers*rounds)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				err := func() error {
					method, headers := http.MethodGet, headersNoBody
					var body []byte
					if (w+i)%2 == 1 {
						method, headers = http.MethodPost, headersWithBody
						body = []byte(fmt.Sprintf(`{"namespace":"oci_computeagent","worker":%d,"round":%d}`, w, i))
					}
					target := fmt.Sprintf("/20180401/metrics?worker=%d&round=%d&name=a%%2Fb", w, i)
					var reader io.Reader
					if body != nil {
						reader = bytes.NewReader(body)
					}
					r, err := http.NewRequest(method, testEndpoint+target, reader)
					if err != nil {
						return err
					}
					if err := s.Sign(r, body); err != nil {
						return fmt.Errorf("Sign: %w", err)
					}
					auth, err := parseAuthorization(r.Header.Get("Authorization"))
					if err != nil {
						return err
					}
					if auth.keyID != testKeyID || auth.headers != headers {
						return fmt.Errorf("keyId %q headers %q", auth.keyID, auth.headers)
					}
					want := []string{testDateLine, "(request-target): " + strings.ToLower(method) + " " + target, testHostLine}
					if body != nil {
						want = append(want, "content-length: "+strconv.Itoa(len(body)), "content-type: application/json", "x-content-sha256: "+sha256Base64(body))
					}
					return verifySignature(pub, lines(want...), auth.signature)
				}()
				if err != nil {
					failures <- fmt.Errorf("worker %d round %d: %w", w, i, err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
}
