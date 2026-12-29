// Package ocisign signs Oracle Cloud Infrastructure (OCI) REST API requests
// with an API signing key, following the "Signature version 1" scheme OCI
// builds on the HTTP Signatures draft. It uses the standard library only.
package ocisign

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/whatap/oci_metrics_exporter/model"
)

// minKeyBits is the smallest RSA modulus New accepts.
const minKeyBits = 2048

// Credentials identify an OCI API signing key. All four fields are required.
type Credentials struct {
	TenancyOCID   string
	UserOCID      string
	Fingerprint   string
	PrivateKeyPEM []byte // PKCS#1 or PKCS#8 RSA private key without a passphrase
}

// String keeps credentials out of logs and formatted errors.
func (Credentials) String() string { return "ocisign.Credentials(redacted)" }

// GoString keeps credentials out of %#v output.
func (Credentials) GoString() string { return "ocisign.Credentials(redacted)" }

// LogValue keeps credentials out of structured logs.
func (Credentials) LogValue() slog.Value { return slog.StringValue("ocisign.Credentials(redacted)") }

var (
	errEncryptedKey = errors.New("ocisign: private key is encrypted; a key protected by a passphrase is not supported")
	errNotRSAKey    = errors.New("ocisign: private key is not an RSA key")
)

// signer implements model.Signer. It is immutable after New and safe for
// concurrent use.
type signer struct {
	keyID string
	key   *rsa.PrivateKey
	now   func() time.Time // replaced by tests
}

// String keeps the key identifier and the key out of logs.
func (*signer) String() string { return "ocisign.signer(redacted)" }

// GoString keeps the key identifier and the key out of %#v output.
func (*signer) GoString() string { return "ocisign.signer(redacted)" }

// New returns a signer for c. The private key must be an RSA key of at least
// 2048 bits in a PKCS#1 ("RSA PRIVATE KEY") or PKCS#8 ("PRIVATE KEY") PEM
// block and must not be encrypted. Error messages never contain the OCIDs,
// the fingerprint or key material.
func New(c Credentials) (model.Signer, error) {
	for _, f := range []struct{ name, value string }{
		{"tenancy OCID", c.TenancyOCID},
		{"user OCID", c.UserOCID},
		{"key fingerprint", c.Fingerprint},
	} {
		if err := checkField(f.name, f.value); err != nil {
			return nil, err
		}
	}
	key, err := parsePrivateKey(c.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}
	return &signer{
		keyID: c.TenancyOCID + "/" + c.UserOCID + "/" + c.Fingerprint,
		key:   key,
		now:   time.Now,
	}, nil
}

// checkField rejects an empty value and any character that would change the
// meaning of the quoted, slash separated keyId parameter.
func checkField(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("ocisign: %s is required", name)
	}
	for _, c := range value {
		if c <= ' ' || c >= 0x7f || c == '"' || c == '/' || c == '\\' {
			return fmt.Errorf("ocisign: %s contains a character that is not allowed (whitespace, quote, slash, backslash or non-ASCII)", name)
		}
	}
	return nil
}

// parsePrivateKey reads the first PEM block of pemBytes. Anything after that
// block (for example the label line the OCI console appends) is ignored.
// Parser errors are replaced by fixed messages so no key bytes can leak.
func parsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	if len(bytes.TrimSpace(pemBytes)) == 0 {
		return nil, errors.New("ocisign: private key is required")
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("ocisign: private key is not PEM encoded")
	}
	if block.Type == "ENCRYPTED PRIVATE KEY" || legacyEncrypted(block) {
		return nil, errEncryptedKey
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("ocisign: private key is not a valid PKCS#1 RSA key")
		}
		key = k
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("ocisign: private key is not a valid PKCS#8 key")
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errNotRSAKey
		}
		key = rk
	case "EC PRIVATE KEY", "DSA PRIVATE KEY":
		return nil, errNotRSAKey
	default:
		return nil, errors.New(`ocisign: unsupported PEM block; expected "RSA PRIVATE KEY" or "PRIVATE KEY"`)
	}
	if key.N == nil || key.N.BitLen() < minKeyBits {
		return nil, fmt.Errorf("ocisign: RSA private key is smaller than %d bits", minKeyBits)
	}
	if err := key.Validate(); err != nil {
		return nil, errors.New("ocisign: RSA private key is not consistent")
	}
	key.Precompute()
	return key, nil
}

// legacyEncrypted reports whether block carries the RFC 1421 headers OpenSSL
// writes for a passphrase protected PKCS#1 key.
func legacyEncrypted(block *pem.Block) bool {
	if _, ok := block.Headers["DEK-Info"]; ok {
		return true
	}
	return strings.Contains(strings.ToUpper(block.Headers["Proc-Type"]), "ENCRYPTED")
}

// Sign adds Date (when absent) and Authorization to r. For POST, PUT and
// PATCH it also sets Content-Type (application/json when absent),
// Content-Length, r.ContentLength and X-Content-SHA256 from body, where a nil
// body is the empty body. Sign the request after its URL and headers are final.
func (s *signer) Sign(r *http.Request, body []byte) error {
	if r == nil || r.URL == nil {
		return errors.New("ocisign: request and request URL are required")
	}
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	if host == "" {
		return errors.New("ocisign: request has no host")
	}
	method := strings.ToUpper(r.Method)
	if method == "" {
		method = http.MethodGet
	}
	withBody := method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch
	if !withBody && len(body) > 0 {
		return fmt.Errorf("ocisign: a %s request cannot carry a signed body", method)
	}
	if r.Header == nil {
		r.Header = make(http.Header)
	}

	date := headerValue(r.Header, "Date")
	if date == "" {
		date = s.now().UTC().Format(http.TimeFormat)
	}
	// RequestURI is what net/http writes on the request line (escaped path,
	// then "?" and the raw query), so the target is signed exactly as sent.
	target := strings.ToLower(method) + " " + r.URL.RequestURI()

	names := []string{"date", "(request-target)", "host"}
	values := []string{date, target, host}
	var contentType, contentLength, contentSHA256 string
	if withBody {
		contentType = headerValue(r.Header, "Content-Type")
		if contentType == "" {
			contentType = "application/json"
		}
		contentLength = strconv.Itoa(len(body))
		sum := sha256.Sum256(body)
		contentSHA256 = base64.StdEncoding.EncodeToString(sum[:])
		names = append(names, "content-length", "content-type", "x-content-sha256")
		values = append(values, contentLength, contentType, contentSHA256)
	}

	lines := make([]string, len(names))
	for i, name := range names {
		if strings.ContainsAny(values[i], "\r\n") {
			return fmt.Errorf("ocisign: %s contains a line break", name)
		}
		lines[i] = name + ": " + values[i]
	}
	digest := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	signature, err := rsa.SignPKCS1v15(nil, s.key, crypto.SHA256, digest[:])
	if err != nil {
		return errors.New("ocisign: RSA signing failed")
	}

	r.Header.Set("Date", date)
	if withBody {
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Content-Length", contentLength)
		r.ContentLength = int64(len(body))
		r.Header.Set("X-Content-SHA256", contentSHA256)
	}
	r.Header.Set("Authorization", `Signature version="1",keyId="`+s.keyID+
		`",algorithm="rsa-sha256",headers="`+strings.Join(names, " ")+
		`",signature="`+base64.StdEncoding.EncodeToString(signature)+`"`)
	return nil
}

// headerValue returns the value of a header as the HTTP Signatures draft
// defines it: every field value trimmed and joined with ", ".
func headerValue(h http.Header, name string) string {
	values := h.Values(name)
	if len(values) == 1 {
		return strings.TrimSpace(values[0])
	}
	trimmed := make([]string, len(values))
	for i, v := range values {
		trimmed[i] = strings.TrimSpace(v)
	}
	return strings.Join(trimmed, ", ")
}
