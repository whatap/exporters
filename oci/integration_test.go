package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whatap/oci_metrics_exporter/collector"
	"github.com/whatap/oci_metrics_exporter/model"
	"github.com/whatap/oci_metrics_exporter/ociapi"
	"github.com/whatap/oci_metrics_exporter/ocisign"
)

// The packages were written against the shared contract one at a time. These
// tests wire the real signer, the real API client and the real collector
// together against a fake OCI Monitoring endpoint that checks the request
// signature with the public key, so a disagreement between the packages (for
// example a signed header the client changes after signing) fails here.

const (
	itTenancy     = "ocid1.tenancy.oc1..exampleuniqueid"
	itUser        = "ocid1.user.oc1..exampleuniqueid"
	itFingerprint = "12:34:56:78:90:ab:cd:ef:12:34:56:78:90:ab:cd:ef"
	itCompartment = "ocid1.compartment.oc1..exampleuniqueid"
	itInstanceA   = "ocid1.instance.oc1.ap-seoul-1.exampleuniqueida"
	itInstanceB   = "ocid1.instance.oc1.ap-seoul-1.exampleuniqueidb"
)

var authParamRE = regexp.MustCompile(`(\w+)="([^"]*)"`)

type fakeTelemetry struct {
	t      *testing.T
	pub    *rsa.PublicKey
	status int // 0 means answer normally

	mu       sync.Mutex
	requests int
	bodies   []map[string]any
}

// verify checks the HTTP signature the way the OCI API gateway does and
// returns the decoded JSON body.
func (f *fakeTelemetry) verify(r *http.Request) (map[string]any, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Signature ") {
		return nil, fmt.Errorf("authorization is not a Signature")
	}
	params := map[string]string{}
	for _, m := range authParamRE.FindAllStringSubmatch(auth, -1) {
		params[m[1]] = m[2]
	}
	if params["version"] != "1" || params["algorithm"] != "rsa-sha256" {
		return nil, fmt.Errorf("version %q algorithm %q", params["version"], params["algorithm"])
	}
	if params["keyId"] != itTenancy+"/"+itUser+"/"+itFingerprint {
		return nil, fmt.Errorf("unexpected keyId")
	}
	names := strings.Fields(params["headers"])
	want := []string{"date", "(request-target)", "host", "content-length", "content-type", "x-content-sha256"}
	for _, w := range want {
		found := false
		for _, n := range names {
			if n == w {
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("header %q is not signed (signed: %v)", w, names)
		}
	}
	sum := sha256.Sum256(body)
	if got := r.Header.Get("X-Content-Sha256"); got != base64.StdEncoding.EncodeToString(sum[:]) {
		return nil, fmt.Errorf("x-content-sha256 does not match the body")
	}
	var lines []string
	for _, n := range names {
		var v string
		switch n {
		case "(request-target)":
			v = strings.ToLower(r.Method) + " " + r.URL.RequestURI()
		case "host":
			v = r.Host
		case "content-length":
			v = fmt.Sprint(r.ContentLength)
		default:
			v = r.Header.Get(n)
		}
		lines = append(lines, n+": "+v)
	}
	sig, err := base64.StdEncoding.DecodeString(params["signature"])
	if err != nil {
		return nil, fmt.Errorf("signature is not base64")
	}
	digest := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	if err := rsa.VerifyPKCS1v15(f.pub, crypto.SHA256, digest[:], sig); err != nil {
		return nil, fmt.Errorf("signature does not verify: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("body is not JSON")
	}
	return decoded, nil
}

func (f *fakeTelemetry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests++
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost || r.URL.Path != "/20180401/metrics/actions/summarizeMetricsData" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":"NotFound","message":"unexpected path"}`)
		return
	}
	if r.URL.Query().Get("compartmentId") != itCompartment || r.URL.Query().Get("compartmentIdInSubtree") != "false" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":"InvalidParameter","message":"compartment"}`)
		return
	}
	body, err := f.verify(r)
	if err != nil {
		f.t.Errorf("fake telemetry: %v", err)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"code":"NotAuthenticated","message":"bad signature"}`)
		return
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.mu.Unlock()
	if f.status != 0 {
		w.WriteHeader(f.status)
		// The message repeats the compartment like OCI sometimes does; the
		// exporter must not pass it on.
		_, _ = fmt.Fprintf(w, `{"code":"NotAuthorizedOrNotFound","message":"Authorization failed or requested resource not found for %s"}`, itCompartment)
		return
	}
	start, err1 := time.Parse(time.RFC3339, fmt.Sprint(body["startTime"]))
	end, err2 := time.Parse(time.RFC3339, fmt.Sprint(body["endTime"]))
	if err1 != nil || err2 != nil {
		f.t.Errorf("fake telemetry: bad time window %v %v", body["startTime"], body["endTime"])
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	stamp := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
	resp := []map[string]any{
		{
			"namespace": "oci_computeagent", "compartmentId": itCompartment, "name": "CpuUtilization",
			"dimensions": map[string]string{"resourceId": itInstanceA, "resourceDisplayName": "vm-a"},
			"metadata":   map[string]string{"unit": "percent"}, "resolution": "5m",
			"aggregatedDatapoints": []map[string]any{
				{"timestamp": stamp(start), "value": 10.0},
				{"timestamp": stamp(start.Add(5 * time.Minute)), "value": 41.5},
				// A point at the window end belongs to the next round.
				{"timestamp": stamp(end), "value": 99.0},
			},
		},
		{
			"namespace": "oci_computeagent", "compartmentId": itCompartment, "name": "CpuUtilization",
			"dimensions": map[string]string{"resourceId": itInstanceB, "resourceDisplayName": `vm "b"`},
			"metadata":   map[string]string{}, "resolution": "5m",
			"aggregatedDatapoints": []map[string]any{
				{"timestamp": stamp(start), "value": 7.25},
			},
		},
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func newTestSigner(t *testing.T) (model.Signer, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	signer, err := ocisign.New(ocisign.Credentials{
		TenancyOCID:   itTenancy,
		UserOCID:      itUser,
		Fingerprint:   itFingerprint,
		PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
	})
	if err != nil {
		t.Fatalf("ocisign.New: %v", err)
	}
	return signer, &key.PublicKey
}

func newIntegrationCollector(t *testing.T, fake *fakeTelemetry, now time.Time) *collector.Collector {
	t.Helper()
	signer, pub := newTestSigner(t)
	fake.pub = pub
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	api, err := ociapi.New(ociapi.Options{
		Signer:     signer,
		HTTPClient: srv.Client(),
		Endpoint:   func(string) string { return srv.URL },
		MaxRetries: 0,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("ociapi.New: %v", err)
	}
	job := model.Job{Region: "ap-seoul-1", CompartmentID: itCompartment, Namespace: "oci_computeagent", Metric: "CpuUtilization", Statistic: "mean"}
	col, err := collector.New(api, []model.Job{job}, collector.Options{
		Interval: 5 * time.Minute,
		Delay:    3 * time.Minute,
		Now:      func() time.Time { return now },
		Version:  "it",
	})
	if err != nil {
		t.Fatalf("collector.New: %v", err)
	}
	return col
}

func scrape(t *testing.T, col *collector.Collector) string {
	t.Helper()
	var buf bytes.Buffer
	if err := col.WriteMetrics(&buf); err != nil {
		t.Fatalf("WriteMetrics: %v", err)
	}
	return buf.String()
}

func TestIntegrationSignedSummarizeToPrometheus(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 8, 30, 0, time.UTC) // window [03:55, 04:05)
	fake := &fakeTelemetry{t: t}
	col := newIntegrationCollector(t, fake, now)

	if err := col.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if fake.requests != 1 || len(fake.bodies) != 1 {
		t.Fatalf("requests = %d, verified bodies = %d, want 1 and 1", fake.requests, len(fake.bodies))
	}
	body := fake.bodies[0]
	if body["namespace"] != "oci_computeagent" || body["query"] != "CpuUtilization[5m].mean()" {
		t.Errorf("request body namespace %v query %v", body["namespace"], body["query"])
	}
	if body["startTime"] != "2026-12-17T03:55:00Z" || body["endTime"] != "2026-12-17T04:05:00Z" {
		t.Errorf("request window %v to %v, want 03:55 to 04:05", body["startTime"], body["endTime"])
	}

	out := scrape(t, col)
	wantLines := []string{
		`oci_computeagent_cpu_utilization_mean{region="ap-seoul-1",compartment_id="` + itCompartment + `",resource_display_name="vm-a",resource_id="` + itInstanceA + `"} 41.5 1797480000000`,
		`oci_computeagent_cpu_utilization_mean{region="ap-seoul-1",compartment_id="` + itCompartment + `",resource_display_name="vm \"b\"",resource_id="` + itInstanceB + `"} 7.25 1797479700000`,
		`oci_exporter_last_refresh_success 1`,
		`oci_exporter_streams 2`,
		`# TYPE oci_computeagent_cpu_utilization_mean gauge`,
	}
	for _, w := range wantLines {
		if !strings.Contains(out, w+"\n") {
			t.Errorf("scrape is missing line\n  %s\nscrape:\n%s", w, out)
		}
	}
	if strings.Contains(out, " 99 ") {
		t.Errorf("the point at the window end was published:\n%s", out)
	}
}

func TestIntegrationUpstreamErrorPublishesNothingAndLeaksNoIdentifiers(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 8, 30, 0, time.UTC)
	fake := &fakeTelemetry{t: t, status: http.StatusNotFound}
	col := newIntegrationCollector(t, fake, now)

	err := col.Refresh(context.Background())
	if err == nil {
		t.Fatal("Refresh returned nil although OCI answered 404")
	}
	for _, secret := range []string{itTenancy, itUser, itFingerprint, itCompartment, "Authorization failed"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q contains %q", err, secret)
		}
	}
	out := scrape(t, col)
	if strings.Contains(out, "oci_computeagent_cpu_utilization_mean{") {
		t.Errorf("a failed job published samples:\n%s", out)
	}
	for _, w := range []string{`oci_exporter_last_refresh_success 0`, `oci_exporter_streams 0`} {
		if !strings.Contains(out, w+"\n") {
			t.Errorf("scrape is missing %q:\n%s", w, out)
		}
	}
	if !regexp.MustCompile(`(?m)^oci_exporter_job_error\{[^}]*metric="CpuUtilization"[^}]*\} 1$`).MatchString(out) {
		t.Errorf("job error is not 1:\n%s", out)
	}
	for _, secret := range []string{itTenancy, itUser, itFingerprint} {
		if strings.Contains(out, secret) {
			t.Errorf("scrape contains %q", secret)
		}
	}
}
