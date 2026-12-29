package ociapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whatap/oci_metrics_exporter/model"
)

const (
	fakeAuth        = `Signature version="1",keyId="fake",signature="ZmFrZQ=="`
	fakeCompartment = "ocid1.compartment.oc1..exampleuniqueid"
	fakeRegion      = "ap-seoul-1"
)

// fakeSigner records the body it was asked to sign and sets a fixed header.
type fakeSigner struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (s *fakeSigner) Sign(r *http.Request, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodies = append(s.bodies, append([]byte(nil), body...))
	r.Header.Set("Authorization", fakeAuth)
	return nil
}

func (s *fakeSigner) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

// fakeClock is the client's clock and Sleep: sleeping records the duration
// and moves the clock forward without waiting.
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	sleeps []time.Duration
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sleeps = append(f.sleeps, d)
	f.t = f.t.Add(d)
	return nil
}

func (f *fakeClock) recorded() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration{}, f.sleeps...)
}

type recordedRequest struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

// recorder is an httptest handler that stores every request and answers
// through reply (hit counts from 1).
type recorder struct {
	mu    sync.Mutex
	reqs  []recordedRequest
	reply func(hit int, w http.ResponseWriter, r *http.Request)
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec.mu.Lock()
	rec.reqs = append(rec.reqs, recordedRequest{r.Method, r.URL.Path, r.URL.Query(), r.Header.Clone(), body})
	hit := len(rec.reqs)
	rec.mu.Unlock()
	rec.reply(hit, w, r)
}

func (rec *recorder) hits() int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return len(rec.reqs)
}

func (rec *recorder) request(i int) recordedRequest {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.reqs[i]
}

func serve(t *testing.T, reply func(hit int, w http.ResponseWriter, r *http.Request)) (*recorder, *httptest.Server) {
	t.Helper()
	rec := &recorder{reply: reply}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	return rec, srv
}

func fixed(status int, body string) func(int, http.ResponseWriter, *http.Request) {
	return func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func newTestClient(t *testing.T, baseURL string, edit func(*Options)) (*Client, *fakeSigner, *fakeClock) {
	t.Helper()
	signer := &fakeSigner{}
	clock := &fakeClock{t: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)}
	o := Options{
		Signer:   signer,
		Endpoint: func(string) string { return baseURL },
		Sleep:    clock.Sleep,
	}
	if edit != nil {
		edit(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.now = clock.Now
	return c, signer, clock
}

func testQuery() model.Query {
	return model.Query{
		Job: model.Job{
			Region:        fakeRegion,
			CompartmentID: fakeCompartment,
			Namespace:     "oci_computeagent",
			Metric:        "CpuUtilization",
			Statistic:     "mean",
		},
		Interval: "5m",
		Start:    time.Date(2026, 12, 17, 9, 50, 0, 123456789, time.FixedZone("KST", 9*3600)),
		End:      time.Date(2026, 12, 17, 10, 0, 0, 0, time.FixedZone("KST", 9*3600)),
	}
}

func assertNoLeak(t *testing.T, err error) {
	t.Helper()
	for _, bad := range []string{"ocid1", "exampleuniqueid", "compartmentId", "?", "secret-message"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("error text %q contains %q", err.Error(), bad)
		}
	}
}

func TestUnrepresentableRequestInterval(t *testing.T) {
	if _, err := New(Options{Signer: &fakeSigner{}, MaxRequestsPerSecond: 1e-15}); err == nil {
		t.Fatal("an overflowing interval would silently disable throttling")
	}
}

func TestCanceledWhileQueuedForAdmission(t *testing.T) {
	c, _, _ := newTestClient(t, "", nil)
	c.gate <- struct{}{}
	defer func() { <-c.gate }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.throttle(ctx); err != context.Canceled || !c.next.IsZero() {
		t.Fatalf("queued cancellation: err=%v next=%v", err, c.next)
	}
}

func TestNewDefaults(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New without Signer: want error")
	}
	c, err := New(Options{Signer: &fakeSigner{}})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.endpoint("ap-seoul-1"); got != "https://telemetry.ap-seoul-1.oraclecloud.com" {
		t.Errorf("default endpoint = %q", got)
	}
	if c.hc.Timeout != 30*time.Second {
		t.Errorf("default timeout = %v", c.hc.Timeout)
	}
	if c.hc.CheckRedirect == nil || c.hc.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Error("default client must not follow redirects")
	}
	if c.interval != 200*time.Millisecond || c.retries != 2 || c.maxBody != 32<<20 {
		t.Errorf("defaults: interval=%v retries=%d maxBody=%d", c.interval, c.retries, c.maxBody)
	}

	own := &http.Client{Timeout: 7 * time.Second}
	c, err = New(Options{Signer: &fakeSigner{}, HTTPClient: own, MaxRequestsPerSecond: 50, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	if c.hc.Timeout != 7*time.Second || c.hc.CheckRedirect == nil || own.CheckRedirect != nil {
		t.Error("caller's client must be copied and the copy must not follow redirects")
	}
	if c.interval != 100*time.Millisecond || c.retries != 0 {
		t.Errorf("rate cap or negative retries: interval=%v retries=%d", c.interval, c.retries)
	}
}

func TestSummarizeRequest(t *testing.T) {
	rec, srv := serve(t, fixed(200, `[]`))
	c, signer, _ := newTestClient(t, srv.URL, nil)

	q := testQuery()
	streams, err := c.Summarize(context.Background(), q)
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if streams == nil || len(streams) != 0 {
		t.Errorf("streams = %#v, want empty non-nil", streams)
	}
	if rec.hits() != 1 {
		t.Fatalf("hits = %d", rec.hits())
	}
	r := rec.request(0)
	if r.Method != http.MethodPost || r.Path != "/20180401/metrics/actions/summarizeMetricsData" {
		t.Errorf("request = %s %s", r.Method, r.Path)
	}
	wantQuery := url.Values{"compartmentId": {fakeCompartment}, "compartmentIdInSubtree": {"false"}}
	if !reflect.DeepEqual(r.Query, wantQuery) {
		t.Errorf("query = %v, want %v", r.Query, wantQuery)
	}
	if r.Header.Get("Authorization") != fakeAuth || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", r.Header)
	}
	wantBody := `{"namespace":"oci_computeagent","query":"CpuUtilization[5m].mean()","startTime":"2026-12-17T00:50:00Z","endTime":"2026-12-17T01:00:00Z","resolution":"5m"}`
	if string(r.Body) != wantBody {
		t.Errorf("body = %s\nwant   %s", r.Body, wantBody)
	}
	if signer.calls() != 1 || !bytes.Equal(signer.bodies[0], r.Body) {
		t.Errorf("signer got %q, server got %q", signer.bodies, r.Body)
	}

	// Resource group and subtree flag are sent when set.
	q.ResourceGroup = "frontend-fleet"
	q.InSubtree = true
	q.Statistic = "p99.9"
	if _, err := c.Summarize(context.Background(), q); err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	r = rec.request(1)
	if got := r.Query.Get("compartmentIdInSubtree"); got != "true" {
		t.Errorf("compartmentIdInSubtree = %q", got)
	}
	var body map[string]string
	if err := json.Unmarshal(r.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["resourceGroup"] != "frontend-fleet" || body["query"] != "CpuUtilization[5m].percentile(0.999)" {
		t.Errorf("body = %v", body)
	}
	if !bytes.Equal(signer.bodies[1], r.Body) {
		t.Error("signer and server saw different bytes")
	}
}

func TestMQL(t *testing.T) {
	for stat, want := range map[string]string{
		"mean":   "CpuUtilization[1m].mean()",
		"sum":    "CpuUtilization[1m].sum()",
		"max":    "CpuUtilization[1m].max()",
		"min":    "CpuUtilization[1m].min()",
		"count":  "CpuUtilization[1m].count()",
		"rate":   "CpuUtilization[1m].rate()",
		"p95":    "CpuUtilization[1m].percentile(0.95)",
		"p99.9":  "CpuUtilization[1m].percentile(0.999)",
		"p99.99": "CpuUtilization[1m].percentile(0.9999)",
		"p50":    "CpuUtilization[1m].percentile(0.5)",
		"p5":     "CpuUtilization[1m].percentile(0.05)",
		"p1":     "CpuUtilization[1m].percentile(0.01)",
	} {
		got, err := buildMQL("CpuUtilization", "1m", stat)
		if err != nil || got != want {
			t.Errorf("buildMQL(%q) = %q, %v; want %q", stat, got, err, want)
		}
	}
	for _, stat := range []string{"", "avg", "p", "p0", "p100", "p00", "p95.", "p.5", "P95", "mean()", "p95)", "p9x"} {
		if got, err := buildMQL("CpuUtilization", "1m", stat); err == nil {
			t.Errorf("buildMQL(%q) = %q, want error", stat, got)
		}
	}
}

func TestRejectIncompleteAndMismatchedStreams(t *testing.T) {
	const valid = `{"namespace":"oci_computeagent","name":"CpuUtilization","compartmentId":"ocid1.compartment.oc1..exampleuniqueid","dimensions":{},"aggregatedDatapoints":[]}`
	for test, invalid := range map[string]string{
		"namespace":    strings.Replace(valid, "oci_computeagent", "other", 1),
		"metric":       strings.Replace(valid, "CpuUtilization", "OtherMetric", 1),
		"compartment":  strings.Replace(valid, "exampleuniqueid", "exampleother", 1),
		"dimensions":   strings.Replace(valid, `"dimensions":{}`, `"dimensions":null`, 1),
		"points":       strings.Replace(valid, `"aggregatedDatapoints":[]`, `"aggregatedDatapoints":null`, 1),
		"missing name": strings.Replace(valid, `"name":"CpuUtilization",`, "", 1),
	} {
		t.Run(test, func(t *testing.T) {
			_, srv := serve(t, fixed(http.StatusOK, `[`+valid+`,`+invalid+`]`))
			c, _, _ := newTestClient(t, srv.URL, nil)
			got, err := c.Summarize(context.Background(), testQuery())
			if err == nil || got != nil {
				t.Fatal("published a stream with invalid identity or missing data")
			}
			if strings.Contains(err.Error(), "example") {
				t.Fatal("error includes an identifier")
			}
		})
	}
}

func TestSummarizeDecodeAndOrdering(t *testing.T) {
	const body = `[
	 {"namespace":"oci_computeagent","resourceGroup":null,"compartmentId":"ocid1.compartment.oc1..exampleuniqueid",
	  "name":"CpuUtilization","dimensions":{"resourceId":"ocid1.instance.oc1..examplea","resourceDisplayName":"web-1"},
	  "metadata":{"unit":"percent"},"resolution":null,
	  "aggregatedDatapoints":[
	    {"timestamp":"2026-12-17T00:55:00Z","value":3.5},
	    {"timestamp":"2026-12-17T00:45:00.000Z","value":1},
	    {"timestamp":"2026-12-17T09:50:00+09:00","value":2.25}]},
	 {"namespace":"oci_computeagent","resourceGroup":"frontend-fleet","compartmentId":"ocid1.compartment.oc1..exampleuniqueid",
	  "name":"CpuUtilization","dimensions":{},"aggregatedDatapoints":[]}
	]`
	_, srv := serve(t, fixed(200, body))
	c, _, _ := newTestClient(t, srv.URL, nil)

	streams, err := c.Summarize(context.Background(), testQuery())
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	at := func(min int) time.Time { return time.Date(2026, 12, 17, 0, min, 0, 0, time.UTC) }
	want := []model.Stream{
		{
			Namespace: "oci_computeagent", Name: "CpuUtilization", CompartmentID: fakeCompartment,
			Dimensions: map[string]string{"resourceId": "ocid1.instance.oc1..examplea", "resourceDisplayName": "web-1"},
			Points:     []model.Point{{Time: at(45), Value: 1}, {Time: at(50), Value: 2.25}, {Time: at(55), Value: 3.5}},
		},
		{
			Namespace: "oci_computeagent", Name: "CpuUtilization", CompartmentID: fakeCompartment,
			ResourceGroup: "frontend-fleet", Dimensions: map[string]string{}, Points: []model.Point{},
		},
	}
	if len(streams) != len(want) {
		t.Fatalf("got %d streams, want %d", len(streams), len(want))
	}
	for i := range want {
		got := streams[i]
		if len(got.Points) != len(want[i].Points) {
			t.Fatalf("stream %d: %d points, want %d", i, len(got.Points), len(want[i].Points))
		}
		for j, p := range want[i].Points {
			if !got.Points[j].Time.Equal(p.Time) || got.Points[j].Value != p.Value {
				t.Errorf("stream %d point %d = %v, want %v", i, j, got.Points[j], p)
			}
		}
		got.Points, want[i].Points = nil, nil
		if !reflect.DeepEqual(got, want[i]) {
			t.Errorf("stream %d = %#v\nwant %#v", i, got, want[i])
		}
	}
}

func TestSummarizeBadResponseIsErrorWithoutPartialResult(t *testing.T) {
	const prefix = `{"namespace":"oci_computeagent","name":"CpuUtilization","compartmentId":"` + fakeCompartment + `","dimensions":{},"aggregatedDatapoints":[`
	good := prefix + `{"timestamp":"2026-12-17T00:55:00Z","value":1}]}`
	badPoint := func(point string) string { return `[` + good + `,` + prefix + point + `]}]` }
	_, server := serve(t, fixed(200, `[`+good+`]`))
	client, _, _ := newTestClient(t, server.URL, nil)
	if streams, err := client.Summarize(context.Background(), testQuery()); err != nil || len(streams) != 1 || len(streams[0].Points) != 1 {
		t.Fatalf("valid control must return one point: %v", err)
	}
	cases := map[string]string{
		"empty body":        ``,
		"not json":          `<html>secret-message</html>`,
		"object":            `{"items":[]}`,
		"null":              `null`,
		"trailing data":     `[` + good + `] [` + good + `]`,
		"truncated":         `[` + good + `,`,
		"null stream":       `[` + good + `,null]`,
		"no timestamp":      badPoint(`{"value":1}`),
		"no value":          badPoint(`{"timestamp":"2026-12-17T00:55:00Z"}`),
		"null value":        badPoint(`{"timestamp":"2026-12-17T00:55:00Z","value":null}`),
		"null datapoint":    badPoint(`null`),
		"bad timestamp":     badPoint(`{"timestamp":"yesterday","value":1}`),
		"numeric timestamp": badPoint(`{"timestamp":1797468900,"value":1}`),
		"infinite value":    badPoint(`{"timestamp":"2026-12-17T00:55:00Z","value":1e999}`),
		"string value":      badPoint(`{"timestamp":"2026-12-17T00:55:00Z","value":"NaN"}`),
		"dimension type":    `[` + strings.Replace(good, `"dimensions":{}`, `"dimensions":{"resourceId":5}`, 1) + `]`,
		"name type":         `[` + strings.Replace(good, `"CpuUtilization"`, `["B"]`, 1) + `]`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, srv := serve(t, fixed(200, body))
			c, _, _ := newTestClient(t, srv.URL, nil)
			streams, err := c.Summarize(context.Background(), testQuery())
			if err == nil || streams != nil {
				t.Fatalf("streams=%v err=%v, want nil streams and an error", streams, err)
			}
			var apiErr *Error
			if errors.As(err, &apiErr) {
				t.Errorf("decode failure must not be an HTTP *Error: %v", err)
			}
			assertNoLeak(t, err)
		})
	}
}

func TestSummarizeNextPageIsError(t *testing.T) {
	rec, srv := serve(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("opc-next-page", "token-2")
		io.WriteString(w, `[{"name":"A","aggregatedDatapoints":[{"timestamp":"2026-12-17T00:55:00Z","value":1}]}]`)
	})
	c, _, _ := newTestClient(t, srv.URL, nil)
	streams, err := c.Summarize(context.Background(), testQuery())
	if err == nil || streams != nil {
		t.Fatalf("streams=%v err=%v, want an error and no partial result", streams, err)
	}
	if rec.hits() != 1 {
		t.Errorf("hits = %d, want 1", rec.hits())
	}
}

func TestListMetricsRejectsAmbiguousInventory(t *testing.T) {
	for _, name := range []string{"", "a\nmetric", fakeCompartment} {
		_, srv := serve(t, fixed(200, fmt.Sprintf(`[{"name":%q}]`, name)))
		c, _, _ := newTestClient(t, srv.URL, nil)
		if refs, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false); err == nil || refs != nil || strings.Contains(err.Error(), fakeCompartment) {
			t.Error("invalid name in discovery output")
		}
	}
	rec, srv := serve(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("opc-next-page", "repeat")
		io.WriteString(w, `[{"name":"A"}]`)
	})
	c, _, _ := newTestClient(t, srv.URL, nil)
	if refs, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false); err == nil || refs != nil || rec.hits() != 2 {
		t.Error("reused an already visited page")
	}
}

func TestListMetricsPagination(t *testing.T) {
	rec, srv := serve(t, func(hit int, w http.ResponseWriter, _ *http.Request) {
		if hit < 3 {
			w.Header().Set("opc-next-page", fmt.Sprintf("tok/%d&x=y", hit+1))
		}
		fmt.Fprintf(w, `[{"namespace":"oci_computeagent","resourceGroup":null,"compartmentId":%q,"name":"Metric%d","dimensions":{"resourceId":"r%d"}}]`,
			fakeCompartment, hit, hit)
	})
	c, signer, _ := newTestClient(t, srv.URL, nil)

	refs, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "oci_computeagent", true)
	if err != nil {
		t.Fatalf("ListMetrics: %v", err)
	}
	if rec.hits() != 3 || len(refs) != 3 {
		t.Fatalf("hits=%d refs=%d, want 3 and 3", rec.hits(), len(refs))
	}
	for i, ref := range refs {
		want := model.MetricRef{
			Namespace: "oci_computeagent", Name: fmt.Sprintf("Metric%d", i+1), CompartmentID: fakeCompartment,
			Dimensions: map[string]string{"resourceId": fmt.Sprintf("r%d", i+1)},
		}
		if !reflect.DeepEqual(ref, want) {
			t.Errorf("ref %d = %#v, want %#v", i, ref, want)
		}
	}
	wantPages := []string{"", "tok/2&x=y", "tok/3&x=y"}
	for i, page := range wantPages {
		r := rec.request(i)
		if r.Method != http.MethodPost || r.Path != "/20180401/metrics/actions/listMetrics" {
			t.Errorf("request %d = %s %s", i, r.Method, r.Path)
		}
		want := url.Values{"compartmentId": {fakeCompartment}, "compartmentIdInSubtree": {"true"}, "limit": {"1000"}}
		if page != "" {
			want.Set("page", page)
		}
		if !reflect.DeepEqual(r.Query, want) {
			t.Errorf("request %d query = %v, want %v", i, r.Query, want)
		}
		if string(r.Body) != `{"namespace":"oci_computeagent"}` || !bytes.Equal(signer.bodies[i], r.Body) {
			t.Errorf("request %d body = %s, signer saw %s", i, r.Body, signer.bodies[i])
		}
	}
}

func TestListMetricsEmptyNamespaceAndEmptyResult(t *testing.T) {
	rec, srv := serve(t, fixed(200, `[]`))
	c, _, _ := newTestClient(t, srv.URL, nil)
	refs, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false)
	if err != nil || refs == nil || len(refs) != 0 {
		t.Fatalf("refs=%#v err=%v", refs, err)
	}
	r := rec.request(0)
	if string(r.Body) != `{}` || r.Query.Get("compartmentIdInSubtree") != "false" {
		t.Errorf("body=%s query=%v", r.Body, r.Query)
	}
}

func TestListMetricsTooManyPages(t *testing.T) {
	rec, srv := serve(t, func(hit int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("opc-next-page", fmt.Sprintf("t%d", hit))
		io.WriteString(w, `[{"name":"A"}]`)
	})
	c, _, _ := newTestClient(t, srv.URL, func(o *Options) { o.MaxRequestsPerSecond = 10 })
	refs, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false)
	if err == nil || refs != nil {
		t.Fatalf("refs=%d err=%v, want an error and no partial result", len(refs), err)
	}
	if rec.hits() != 200 {
		t.Errorf("hits = %d, want 200", rec.hits())
	}
}

func TestListMetricsBadPageIsError(t *testing.T) {
	_, srv := serve(t, func(hit int, w http.ResponseWriter, _ *http.Request) {
		if hit == 1 {
			w.Header().Set("opc-next-page", "t2")
			io.WriteString(w, `[{"name":"A"}]`)
			return
		}
		io.WriteString(w, `{"name":"B"}`)
	})
	c, _, _ := newTestClient(t, srv.URL, nil)
	if refs, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false); err == nil || refs != nil {
		t.Fatalf("refs=%v err=%v, want an error and no partial result", refs, err)
	}
}

func TestRetry429Then200(t *testing.T) {
	rec, srv := serve(t, func(hit int, w http.ResponseWriter, _ *http.Request) {
		if hit <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"code":"TooManyRequests","message":"secret-message"}`)
			return
		}
		io.WriteString(w, `[{"namespace":"oci_computeagent","name":"CpuUtilization","compartmentId":"ocid1.compartment.oc1..exampleuniqueid","dimensions":{},"aggregatedDatapoints":[]}]`)
	})
	c, signer, clock := newTestClient(t, srv.URL, nil)
	streams, err := c.Summarize(context.Background(), testQuery())
	if err != nil || len(streams) != 1 {
		t.Fatalf("streams=%v err=%v", streams, err)
	}
	if rec.hits() != 3 || signer.calls() != 3 {
		t.Errorf("hits=%d signer calls=%d, want 3 and 3 (every attempt is signed)", rec.hits(), signer.calls())
	}
	if got, want := clock.recorded(), []time.Duration{time.Second, 2 * time.Second}; !reflect.DeepEqual(got, want) {
		t.Errorf("sleeps = %v, want %v", got, want)
	}
}

func TestRetryAfterHeader(t *testing.T) {
	for header, want := range map[string]time.Duration{"7": 7 * time.Second, "120": 30 * time.Second, "soon": time.Second, "-3": time.Second} {
		rec, srv := serve(t, func(hit int, w http.ResponseWriter, _ *http.Request) {
			if hit == 1 {
				w.Header().Set("Retry-After", header)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `[]`)
		})
		c, _, clock := newTestClient(t, srv.URL, nil)
		if _, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false); err != nil {
			t.Fatalf("retry-after %q: %v", header, err)
		}
		if got := clock.recorded(); rec.hits() != 2 || !reflect.DeepEqual(got, []time.Duration{want}) {
			t.Errorf("retry-after %q: hits=%d sleeps=%v, want 2 and [%v]", header, rec.hits(), got, want)
		}
	}
}

func TestRetriesExhausted(t *testing.T) {
	for _, tc := range []struct{ maxRetries, wantHits int }{{0, 3}, {-1, 1}, {1, 2}, {4, 5}} {
		rec, srv := serve(t, fixed(http.StatusInternalServerError, `{"code":"InternalServerError","message":"secret-message"}`))
		c, _, clock := newTestClient(t, srv.URL, func(o *Options) { o.MaxRetries = tc.maxRetries })
		streams, err := c.Summarize(context.Background(), testQuery())
		var apiErr *Error
		if streams != nil || !errors.As(err, &apiErr) {
			t.Fatalf("MaxRetries %d: streams=%v err=%v, want *Error", tc.maxRetries, streams, err)
		}
		if *apiErr != (Error{Operation: "SummarizeMetricsData", Status: 500, Code: "InternalServerError"}) {
			t.Errorf("MaxRetries %d: error = %#v", tc.maxRetries, *apiErr)
		}
		if rec.hits() != tc.wantHits || len(clock.recorded()) != tc.wantHits-1 {
			t.Errorf("MaxRetries %d: hits=%d sleeps=%v, want %d hits", tc.maxRetries, rec.hits(), clock.recorded(), tc.wantHits)
		}
		assertNoLeak(t, err)
	}
}

func Test400IsNotRetried(t *testing.T) {
	rec, srv := serve(t, fixed(http.StatusBadRequest, `{"code":"InvalidParameter","message":"secret-message ocid1.compartment.oc1..exampleuniqueid"}`))
	c, _, clock := newTestClient(t, srv.URL, nil)

	_, err := c.Summarize(context.Background(), testQuery())
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if *apiErr != (Error{Operation: "SummarizeMetricsData", Status: 400, Code: "InvalidParameter"}) {
		t.Errorf("error = %#v", *apiErr)
	}
	if err.Error() != "ociapi: SummarizeMetricsData: HTTP 400 (InvalidParameter)" {
		t.Errorf("error text = %q", err.Error())
	}
	assertNoLeak(t, err)

	_, err = c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false)
	if !errors.As(err, &apiErr) || apiErr.Operation != "ListMetrics" || apiErr.Status != 400 {
		t.Errorf("ListMetrics err = %v", err)
	}
	if rec.hits() != 2 || len(clock.recorded()) != 1 {
		// Two operations, one request each; the single sleep is the limiter gap.
		t.Errorf("hits=%d sleeps=%v, want 2 hits and no retry wait", rec.hits(), clock.recorded())
	}
}

func TestErrorCodeIsSanitized(t *testing.T) {
	for body, want := range map[string]string{
		`{"code":"NotAuthorizedOrNotFound","message":"m"}`: "NotAuthorizedOrNotFound",
		`{"code":"ocid1.tenancy.oc1..exampleuniqueid"}`:    "",
		`{"code":"bad code?x=1"}`:                          "",
		`{"code":7}`:                                       "",
		`not json`:                                         "",
		``:                                                 "",
		`{"code":"` + strings.Repeat("A", 65) + `"}`:             "",
		`{"message":"secret-message","code":"TooManyRequests" }`: "TooManyRequests",
	} {
		_, srv := serve(t, fixed(http.StatusNotFound, body))
		c, _, _ := newTestClient(t, srv.URL, nil)
		_, err := c.Summarize(context.Background(), testQuery())
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 404 || apiErr.Code != want {
			t.Errorf("body %q: err = %v, want status 404 code %q", body, err, want)
		}
		if err != nil {
			assertNoLeak(t, err)
		}
	}
}

func TestRedirectIsErrorAndCredentialsStayHome(t *testing.T) {
	target, targetSrv := serve(t, fixed(200, `[]`))
	for _, status := range []int{301, 302, 303, 307, 308} {
		rec, srv := serve(t, func(_ int, w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", targetSrv.URL+r.URL.RequestURI())
			w.WriteHeader(status)
		})
		c, _, clock := newTestClient(t, srv.URL, func(o *Options) {
			// A caller-supplied client that would follow redirects.
			o.HTTPClient = &http.Client{Timeout: 5 * time.Second}
		})
		streams, err := c.Summarize(context.Background(), testQuery())
		var apiErr *Error
		if streams != nil || !errors.As(err, &apiErr) || apiErr.Status != status {
			t.Errorf("status %d: streams=%v err=%v, want *Error with that status", status, streams, err)
		}
		if rec.hits() != 1 || len(clock.recorded()) != 0 {
			t.Errorf("status %d: hits=%d sleeps=%v, want one request and no retry", status, rec.hits(), clock.recorded())
		}
		if rec.request(0).Header.Get("Authorization") != fakeAuth {
			t.Errorf("status %d: first server did not get the signature", status)
		}
	}
	if target.hits() != 0 {
		t.Errorf("redirect target got %d requests (Authorization %q), want 0",
			target.hits(), target.request(0).Header.Get("Authorization"))
	}
}

func TestOversizedBody(t *testing.T) {
	big := `[{"namespace":"oci_computeagent","name":"CpuUtilization","compartmentId":"ocid1.compartment.oc1..exampleuniqueid","dimensions":{"padding":"` + strings.Repeat("A", 2048) + `"},"aggregatedDatapoints":[]}]`
	_, srv := serve(t, fixed(200, big))
	c, _, _ := newTestClient(t, srv.URL, nil)
	if c.maxBody != 32<<20 {
		t.Fatalf("default limit = %d, want 32 MiB", c.maxBody)
	}
	if streams, err := c.Summarize(context.Background(), testQuery()); err != nil || len(streams) != 1 {
		t.Fatalf("below the limit: streams=%d err=%v", len(streams), err)
	}

	c.maxBody = int64(len(big)) // exactly at the limit is fine
	if _, err := c.Summarize(context.Background(), testQuery()); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	c.maxBody = int64(len(big)) - 1
	streams, err := c.Summarize(context.Background(), testQuery())
	if err == nil || streams != nil {
		t.Fatalf("over the limit: streams=%d err=%v, want an error", len(streams), err)
	}
	if refs, err := c.ListMetrics(context.Background(), fakeRegion, fakeCompartment, "", false); err == nil || refs != nil {
		t.Fatalf("ListMetrics over the limit: refs=%d err=%v, want an error", len(refs), err)
	}
}

func TestContextCancelDuringWait(t *testing.T) {
	rec, srv := serve(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	// Default Sleep: a real, context-aware timer.
	c, _, _ := newTestClient(t, srv.URL, func(o *Options) { o.Sleep = nil })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	streams, err := c.Summarize(ctx, testQuery())
	if streams != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("streams=%v err=%v, want context.Canceled", streams, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("cancellation took %v", took)
	}
	if rec.hits() != 1 {
		t.Errorf("hits = %d, want 1", rec.hits())
	}

	// A context that is already done never reaches the server or the signer.
	c2, signer, _ := newTestClient(t, srv.URL, nil)
	if _, err := c2.Summarize(ctx, testQuery()); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if rec.hits() != 1 || signer.calls() != 0 {
		t.Errorf("hits=%d signer calls=%d after a cancelled call", rec.hits(), signer.calls())
	}
}

func TestContextCancelDuringLimiterWait(t *testing.T) {
	rec, srv := serve(t, fixed(200, `[]`))
	ctx, cancel := context.WithCancel(context.Background())
	var waits []time.Duration
	c, _, _ := newTestClient(t, srv.URL, func(o *Options) {
		o.Sleep = func(ctx context.Context, d time.Duration) error {
			waits = append(waits, d)
			cancel()
			return ctx.Err()
		}
	})
	if _, err := c.Summarize(ctx, testQuery()); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if _, err := c.Summarize(ctx, testQuery()); !errors.Is(err, context.Canceled) {
		t.Fatalf("second call err = %v, want context.Canceled", err)
	}
	if rec.hits() != 1 || !reflect.DeepEqual(waits, []time.Duration{200 * time.Millisecond}) {
		t.Errorf("hits=%d waits=%v, want 1 hit and one 200ms limiter wait", rec.hits(), waits)
	}
}

// One request per 100 seconds. A refresh at t=60s times out before its
// slot; the refresh at t=120s must be able to run without another wait.
func TestCanceledWaitDoesNotDelayNextRefresh(t *testing.T) {
	rec, srv := serve(t, fixed(200, `[]`))
	c, signer, clock := newTestClient(t, srv.URL, func(o *Options) { o.MaxRequestsPerSecond = 0.01 })
	ctx := context.Background()
	if _, err := c.Summarize(ctx, testQuery()); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	clock.Sleep(ctx, time.Minute)
	c.sleep = func(ctx context.Context, d time.Duration) error {
		if d != 40*time.Second {
			t.Errorf("unexpected wait %s", d)
		}
		cancel()
		return ctx.Err()
	}
	if _, err := c.Summarize(canceled, testQuery()); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait returned %v, want cancellation", err)
	}
	clock.Sleep(ctx, time.Minute)
	before := clock.Now()
	c.sleep = clock.Sleep
	if _, err := c.ListMetrics(ctx, fakeRegion, fakeCompartment, "", false); err != nil {
		t.Fatal(err)
	}
	if extra := clock.Now().Sub(before); extra != 0 || rec.hits() != 2 || signer.calls() != 2 {
		t.Fatalf("after cancellation: extra wait %s, requests %d, signatures %d", extra, rec.hits(), signer.calls())
	}
}

func TestInvalidInputNeverReachesServer(t *testing.T) {
	rec, srv := serve(t, fixed(200, `[]`))
	c, signer, _ := newTestClient(t, srv.URL, nil)
	ctx := context.Background()

	edits := map[string]func(*model.Query){
		"region empty":        func(q *model.Query) { q.Region = "" },
		"region upper":        func(q *model.Query) { q.Region = "AP-SEOUL-1" },
		"region host":         func(q *model.Query) { q.Region = "ap-seoul-1.example.com/x" },
		"region no number":    func(q *model.Query) { q.Region = "ap-seoul" },
		"region newline":      func(q *model.Query) { q.Region = "ap-seoul-1\n" },
		"compartment empty":   func(q *model.Query) { q.CompartmentID = "" },
		"compartment no ocid": func(q *model.Query) { q.CompartmentID = "compartment-1" },
		"compartment query":   func(q *model.Query) { q.CompartmentID = fakeCompartment + "&limit=1" },
		"compartment space":   func(q *model.Query) { q.CompartmentID = "ocid1.compartment.oc1..example id" },
		"compartment upper":   func(q *model.Query) { q.CompartmentID = "ocid1.compartment.oc1..EXAMPLE" },
		"namespace empty":     func(q *model.Query) { q.Namespace = "" },
		"namespace quote":     func(q *model.Query) { q.Namespace = `oci_"x` },
		"namespace digit":     func(q *model.Query) { q.Namespace = "1oci" },
		"metric empty":        func(q *model.Query) { q.Metric = "" },
		"metric mql":          func(q *model.Query) { q.Metric = "CpuUtilization[1m].max(),Mem" },
		"metric brace":        func(q *model.Query) { q.Metric = `Cpu{resourceId="x"}` },
		"metric dash":         func(q *model.Query) { q.Metric = "Cpu-Utilization" },
		"interval empty":      func(q *model.Query) { q.Interval = "" },
		"interval zero":       func(q *model.Query) { q.Interval = "0m" },
		"interval seconds":    func(q *model.Query) { q.Interval = "30s" },
		"interval mql":        func(q *model.Query) { q.Interval = "5m]{a=\"b\"}[5m" },
		"interval bare":       func(q *model.Query) { q.Interval = "5" },
		"statistic empty":     func(q *model.Query) { q.Statistic = "" },
		"statistic unknown":   func(q *model.Query) { q.Statistic = "median" },
		"statistic p0":        func(q *model.Query) { q.Statistic = "p0" },
		"statistic p100":      func(q *model.Query) { q.Statistic = "p100" },
		"statistic mql":       func(q *model.Query) { q.Statistic = "mean().grouping" },
		"resource group":      func(q *model.Query) { q.ResourceGroup = "a b" },
		"zero start":          func(q *model.Query) { q.Start = time.Time{} },
		"end before start":    func(q *model.Query) { q.End = q.Start.Add(-time.Minute) },
		"empty window":        func(q *model.Query) { q.End = q.Start },
	}
	for name, edit := range edits {
		q := testQuery()
		edit(&q)
		streams, err := c.Summarize(ctx, q)
		if err == nil || streams != nil {
			t.Errorf("%s: streams=%v err=%v, want an error", name, streams, err)
			continue
		}
		assertNoLeak(t, err)
	}

	listCases := map[string][3]string{
		"region":      {"seoul", fakeCompartment, "oci_computeagent"},
		"compartment": {fakeRegion, "ocid1.compartment.oc1..example?x", "oci_computeagent"},
		"empty ocid":  {fakeRegion, "", "oci_computeagent"},
		"namespace":   {fakeRegion, fakeCompartment, "oci computeagent"},
	}
	for name, in := range listCases {
		refs, err := c.ListMetrics(ctx, in[0], in[1], in[2], false)
		if err == nil || refs != nil {
			t.Errorf("ListMetrics %s: refs=%v err=%v, want an error", name, refs, err)
			continue
		}
		assertNoLeak(t, err)
	}

	if rec.hits() != 0 || signer.calls() != 0 {
		t.Errorf("invalid input caused %d requests and %d signatures", rec.hits(), signer.calls())
	}
}

func TestInvalidEndpointSendsNothing(t *testing.T) {
	for _, endpoint := range []string{"", "telemetry.example.com", "ftp://example.com", "https://user:pw@example.com", "https://example.com/?a=b", "://x"} {
		c, signer, _ := newTestClient(t, endpoint, nil)
		if _, err := c.Summarize(context.Background(), testQuery()); err == nil || signer.calls() != 0 {
			t.Errorf("endpoint %q: err=%v signer calls=%d, want an error before signing", endpoint, err, signer.calls())
		}
	}
}

func TestLimiterSpacing(t *testing.T) {
	rec, srv := serve(t, fixed(200, `[]`))
	c, _, clock := newTestClient(t, srv.URL, nil) // default 5 requests per second
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := c.Summarize(ctx, testQuery()); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ListMetrics(ctx, fakeRegion, fakeCompartment, "", false); err != nil {
			t.Fatal(err)
		}
	}
	gap := 200 * time.Millisecond
	if got, want := clock.recorded(), []time.Duration{gap, gap, gap}; rec.hits() != 4 || !reflect.DeepEqual(got, want) {
		t.Errorf("hits=%d sleeps=%v, want 4 and %v (both operations share one limiter)", rec.hits(), got, want)
	}

	// After an idle period the next request goes out at once.
	clock.Sleep(ctx, time.Second)
	before := len(clock.recorded())
	if _, err := c.Summarize(ctx, testQuery()); err != nil {
		t.Fatal(err)
	}
	if after := len(clock.recorded()); after != before {
		t.Errorf("idle client waited: %v", clock.recorded()[before:])
	}

	// Above the cap the rate is 10 per second; concurrent callers still queue.
	c, _, clock = newTestClient(t, srv.URL, func(o *Options) { o.MaxRequestsPerSecond = 1000 })
	frozen := clock.Now()
	c.now = func() time.Time { return frozen } // nobody's sleep moves the clock
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Summarize(ctx, testQuery()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	total := time.Duration(0)
	for _, d := range clock.recorded() {
		total += d
	}
	if n := len(clock.recorded()); n != 3 || total != 600*time.Millisecond {
		t.Errorf("concurrent sleeps = %v, want 100ms, 200ms and 300ms in any order", clock.recorded())
	}
}

// net/http quotes a Location or status line it cannot parse, and that text
// comes from the other side.
func TestTransportErrorDoesNotRepeatTheAnswer(t *testing.T) {
	_, srv := serve(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[ocid1.compartment.oc1..exampleuniqueid")
		w.WriteHeader(http.StatusFound)
	})
	c, _, _ := newTestClient(t, srv.URL, nil)
	_, err := c.Summarize(context.Background(), testQuery())
	if err == nil {
		t.Fatal("want an error")
	}
	assertNoLeak(t, err)
}

func TestTransportErrorDoesNotLeakURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	c, _, clock := newTestClient(t, base, nil)
	_, err := c.Summarize(context.Background(), testQuery())
	if err == nil {
		t.Fatal("want a transport error")
	}
	var apiErr *Error
	if errors.As(err, &apiErr) {
		t.Errorf("transport failure must not be an HTTP *Error: %v", err)
	}
	assertNoLeak(t, err)
	if !strings.Contains(err.Error(), "refused") { // -list.metrics is how an operator finds the cause
		t.Errorf("the cause is gone: %v", err)
	}
	if len(clock.recorded()) != 0 {
		t.Errorf("transport errors are not retried, sleeps = %v", clock.recorded())
	}
}
