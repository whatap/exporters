package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RobustPerception/azure_metrics_exporter/config"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	yaml "gopkg.in/yaml.v2"
)

const eventHubID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.EventHub/namespaces/demo"

// Metric value responses, keyed by the metricnames of the request.
var fakeMetricResponses = map[string]string{
	// OutgoingMessages comes first and has no time series in the window. The
	// IncomingMessages series after it must still be exported. hub-a appears
	// twice to check that a repeated series does not fail the whole scrape.
	"IncomingMessages,OutgoingMessages": `{"value": [
	  {"name": {"value": "OutgoingMessages"}, "unit": "Count", "timeseries": []},
	  {"name": {"value": "IncomingMessages"}, "unit": "Count", "timeseries": [
	    {"metadatavalues": [{"name": {"value": "entityname"}, "value": "hub-a"}], "data": [{"total": 10, "count": 1}, {"total": 40, "count": 4}]},
	    {"metadatavalues": [{"name": {"value": "entityname"}, "value": "hub-b"}], "data": [{"total": 5, "count": 1}]},
	    {"metadatavalues": [{"name": {"value": "entityname"}, "value": "hub-a"}], "data": [{"total": 99, "count": 99}]}
	  ]}
	]}`,
	"ActiveConnections": `{"value": [
	  {"name": {"value": "ActiveConnections"}, "unit": "Count", "timeseries": [{"data": [{"total": 30, "count": 3}]}]}
	]}`,
}

type fakeAzure struct {
	mu             sync.Mutex
	metricRequests []*url.URL
	errorContent   string
	batchResponse  func(batchBody) (int, string)
}

func (f *fakeAzure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/oauth2/token"):
		fmt.Fprintf(w, `{"access_token": "token", "expires_on": "%d"}`, time.Now().Add(time.Hour).Unix())
	case r.URL.Path == "/batch":
		var body batchBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if f.batchResponse != nil {
			if status, content := f.batchResponse(body); status != 0 {
				w.WriteHeader(status)
				fmt.Fprint(w, content)
				return
			}
		}
		var responses []string
		for _, req := range body.Requests {
			u, err := url.Parse(req.RelativeURL)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if !strings.HasSuffix(u.Path, "/providers/microsoft.insights/metrics") {
				responses = append(responses, fmt.Sprintf(`{"httpStatusCode": 200, "content": {"id": %q, "name": "demo", "type": "Microsoft.EventHub/namespaces", "location": "koreacentral"}}`, eventHubID))
				continue
			}
			f.mu.Lock()
			f.metricRequests = append(f.metricRequests, u)
			f.mu.Unlock()
			content, ok := fakeMetricResponses[u.Query().Get("metricnames")]
			if !ok {
				content := f.errorContent
				if content == "" {
					content = `{"error": {"code": "BadRequest", "message": "unexpected metricnames"}}`
				}
				responses = append(responses, `{"httpStatusCode": 400, "content": `+content+`}`)
				continue
			}
			responses = append(responses, `{"httpStatusCode": 200, "content": `+content+`}`)
		}
		fmt.Fprintf(w, `{"responses": [%s]}`, strings.Join(responses, ","))
	default:
		http.NotFound(w, r)
	}
}

func seriesByLabels(t *testing.T, families []*dto.MetricFamily, name string) map[string]float64 {
	t.Helper()
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		out := map[string]float64{}
		for _, m := range mf.GetMetric() {
			var pairs []string
			for _, lp := range m.GetLabel() {
				pairs = append(pairs, lp.GetName()+"="+lp.GetValue())
			}
			sort.Strings(pairs)
			out[strings.Join(pairs, ",")] = m.GetGauge().GetValue()
		}
		return out
	}
	return nil
}

func setupDiagnosticCollector(t *testing.T, handler http.Handler) *prometheus.Registry {
	t.Helper()
	oldConfig, oldClient, oldBatchSize, oldStatus := sc.C, ac, batchSize, lastStatus
	t.Cleanup(func() { sc.C, ac, batchSize, lastStatus = oldConfig, oldClient, oldBatchSize, oldStatus })
	lastStatus = &statusHolder{}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	sc.C = &config.Config{
		ActiveDirectoryAuthorityURL: srv.URL + "/",
		ResourceManagerURL:          srv.URL + "/",
		Credentials:                 config.Credentials{SubscriptionID: "sub", TenantID: "tenant", ClientID: "client", ClientSecret: "secret"},
		Targets: []config.Target{{
			Resource: "/resourceGroups/rg/providers/Microsoft.EventHub/namespaces/demo",
			Metrics: []config.Metric{
				{Name: "MissingOne", Aggregations: []string{"Average"}},
				{Name: "MissingTwo", Aggregations: []string{"Average"}},
				{Name: "ActiveConnections", Aggregations: []string{"Total", "Count"}},
			},
		}},
	}
	ac = NewAzureClient()
	ac.APIVersions = APIVersionMap{"Microsoft.EventHub/namespaces": "2024-01-01"}
	reg := prometheus.NewRegistry()
	reg.MustRegister(&Collector{})
	return reg
}

func mustRegexp(t *testing.T, expr string) (re config.Regexp) {
	t.Helper()
	if err := yaml.Unmarshal([]byte(expr), &re); err != nil {
		t.Fatal(err)
	}
	return re
}

func captureDiagnosticLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func TestCollectMetricErrorDiagnostics(t *testing.T) {
	for _, content := range []string{
		`{"code":"BadRequest","message":"unsupported metric"}`,
		`{"error":{"code":"BadRequest","message":"unsupported metric"}}`,
	} {
		t.Run(content, func(t *testing.T) {
			logs := captureDiagnosticLogs(t)
			reg := setupDiagnosticCollector(t, &fakeAzure{errorContent: content})
			families, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"400", "BadRequest", "unsupported metric", sc.C.Targets[0].Resource, "metrics=MissingOne ", "metrics=MissingTwo ", "Average"} {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("missing %q in logs: %s", want, logs.String())
				}
			}
			got := seriesByLabels(t, families, "activeconnections_count_total")
			if len(got) != 1 {
				t.Fatalf("healthy request lost: %v", got)
			}
			for _, value := range got {
				if value != 30 {
					t.Errorf("healthy value = %v", value)
				}
			}
		})
	}
}

func TestCollectContinuesAfterBadBatch(t *testing.T) {
	for _, phase := range []string{"lookup", "metrics"} {
		for _, failure := range []struct {
			name   string
			status int
			body   string
		}{
			{"throttled", 429, `{"message":"slow down"}`},
			{"throttled with responses", 429, `{"responses":[{"httpStatusCode":200,"content":{"value":[{"name":{"value":"ActiveConnections"},"unit":"Count","timeseries":[{"data":[{"total":999}]}]}]}}]}`},
			{"missing", 200, `{"responses":[]}`},
			{"extra", 200, `{"responses":[{},{}]}`},
			{"plain error", 503, `service unavailable`},
		} {
			t.Run(phase+"/"+failure.name, func(t *testing.T) {
				logs := captureDiagnosticLogs(t)
				failed := false
				fake := &fakeAzure{batchResponse: func(body batchBody) (int, string) {
					isMetric := strings.Contains(body.Requests[0].RelativeURL, "/providers/microsoft.insights/metrics")
					if !failed && isMetric == (phase == "metrics") {
						failed = true
						return failure.status, failure.body
					}
					return 0, ""
				}}
				reg := setupDiagnosticCollector(t, fake)
				// Identical healthy targets make this independent of metric-group map order.
				target := sc.C.Targets[0]
				target.Metrics = []config.Metric{{Name: "ActiveConnections", Aggregations: []string{"Total", "Count"}}}
				sc.C.Targets = []config.Target{target, target}
				batchSize = 1
				families, err := reg.Gather()
				if err != nil {
					t.Fatalf("batch failure failed scrape: %v", err)
				}
				if !failed {
					t.Fatal("failure was not injected")
				}
				for _, want := range []string{fmt.Sprintf("status=%d", failure.status), "requests=1", failure.body} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("missing %q: %s", want, logs.String())
					}
				}
				if got := seriesByLabels(t, families, "activeconnections_count_total"); len(got) != 1 {
					t.Fatalf("next batch lost: %v", got)
				} else {
					for _, value := range got {
						if value != 30 {
							t.Errorf("healthy value = %v", value)
						}
					}
				}
				if phase == "lookup" && len(fake.metricRequests) != 2 {
					t.Errorf("the metrics do not need the lookup, metric requests = %d", len(fake.metricRequests))
				}
			})
		}
	}
}

func TestDiagnosticBoundaries(t *testing.T) {
	setupDiagnosticCollector(t, &fakeAzure{})
	for _, tc := range []struct{ name, input, want string }{
		{"raw JSON", `{ "z": "first", "a": "second" }`, `{ "z": "first", "a": "second" }`},
		{"ASCII limit", strings.Repeat("a", 1001), strings.Repeat("a", 1000)},
		{"UTF8 limit", strings.Repeat("a", 999) + "한", strings.Repeat("a", 999)},
		{"UTF8 exact", strings.Repeat("a", 997) + "한", strings.Repeat("a", 997) + "한"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := diagnosticText(tc.input)
			if got != tc.want || !utf8.ValidString(got) {
				t.Fatalf("diagnostic mismatch: got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCollectDiagnosticBodyPrefix(t *testing.T) {
	for _, mode := range []string{"fallback", "lookup", "metrics"} {
		t.Run(mode, func(t *testing.T) {
			logs := captureDiagnosticLogs(t)
			body := `{ "unexpected": "` + strings.Repeat("a", 1100) + `" }`
			fake := &fakeAzure{errorContent: body}
			if mode != "fallback" {
				fake.batchResponse = func(b batchBody) (int, string) {
					isMetric := strings.Contains(b.Requests[0].RelativeURL, "/providers/microsoft.insights/metrics")
					if isMetric == (mode == "metrics") {
						return 429, body
					}
					return 0, ""
				}
			}
			reg := setupDiagnosticCollector(t, fake)
			if _, err := reg.Gather(); err != nil {
				t.Fatal(err)
			}
			marker := "body="
			if mode == "fallback" {
				marker = "message="
			}
			_, text, ok := strings.Cut(logs.String(), marker)
			if !ok {
				t.Fatalf("missing diagnostic: %s", logs.String())
			}
			if mode == "fallback" {
				text, _, _ = strings.Cut(text, " URL=")
			} else {
				text, _, _ = strings.Cut(text, "\n")
			}
			if text != body[:1000] {
				t.Fatalf("body prefix not preserved: bytes=%d", len(text))
			}
		})
	}
}

func TestMetricDiagnosticURLRedaction(t *testing.T) {
	setupDiagnosticCollector(t, &fakeAzure{})
	logs := captureDiagnosticLogs(t)
	rawURL := "https://user:synthetic-pass@example.invalid/path?metricnames=One%2CTwo&sig=synthetic-signature"
	rm := resourceMeta{resourceID: "/synthetic/resource", resourceURL: rawURL, metrics: "One,Two", aggregations: []string{"Total", "Count"}}
	(&Collector{}).extractMetrics(nil, rm, 400, json.RawMessage(`{"code":"BadRequest","message":"bad metric"}`), newPublished())
	text := logs.String()
	prefix, suffix, ok := strings.Cut(strings.TrimSuffix(text, "\n"), " URL=")
	if !ok || !strings.Contains(prefix, "metrics=One,Two aggregations=Total,Count code=BadRequest message=bad metric") || !strings.HasPrefix(suffix, "https://") {
		t.Fatalf("unexpected log fields/order: %s", text)
	}
	if strings.Contains(text, "synthetic-pass") || strings.Contains(text, "synthetic-signature") {
		t.Fatalf("unsafe URL: %s", text)
	}
	if rm.resourceURL != rawURL {
		t.Fatal("logging mutated request URL")
	}
}

func TestDiagnosticSensitiveValues(t *testing.T) {
	setupDiagnosticCollector(t, &fakeAzure{})
	for _, input := range []string{
		`{"message":"sig=synthetic-value", "headers":{"any":"synthetic-value"}}`,
		`{"message":"quoted \"word\" password=synthetic-value", "x-api-key":"synthetic-value"}`,
		`{"error":{"message":"client_secret=synthetic-value"},"access_token":["synthetic-value"]}`,
		`{"sig":"synthetic-value","sig":"synthetic-value","nested":[{"password":"synthetic-value"}]}`,
		`https://user:synthetic-value@example.invalid/?sig=synthetic-value&api_key=synthetic-value`,
		`https://example.invalid/?sig%3Dsynthetic-value&other=ok`,
		"Authorization: Bearer synthetic-value\r\nX-Api-Key: synthetic-value\nCookie: synthetic-value",
		strings.Repeat("a", 980) + " password=" + strings.Repeat("synthetic-value", 20),
	} {
		got := diagnosticText(input)
		if strings.Contains(got, "synthetic-value") || strings.ContainsAny(got, "\r\n") || len(got) > 1000 || !utf8.ValidString(got) {
			t.Errorf("unsafe diagnostic: %q", got)
		}
		if json.Valid([]byte(input)) && !json.Valid([]byte(got)) {
			t.Errorf("redaction damaged short JSON: %q", got)
		}
	}
}

func TestDiagnosticRedactionAndBodyLimit(t *testing.T) {
	for _, mode := range []string{"message", "fallback", "batch"} {
		t.Run(mode, func(t *testing.T) {
			logs := captureDiagnosticLogs(t)
			payload := "diagnostic-start Authorization: Bearer bearer-value\r\nX-Api-Key: header-value\nhttps://user:pass@example.invalid/path?sig=signature-value&access_token=query-value " + strings.Repeat("x", 1200) + "END-MARKER"
			encoded, _ := json.Marshal(payload)
			content := `{"code":"BadRequest","message":` + string(encoded) + `}`
			if mode == "fallback" {
				content = `{"unexpected":` + string(encoded) + `,"headers":{"custom":"hidden-header"}}`
			}
			fake := &fakeAzure{errorContent: content}
			if mode == "batch" {
				fake.batchResponse = func(batchBody) (int, string) { return 429, content }
			}
			reg := setupDiagnosticCollector(t, fake)
			if _, err := reg.Gather(); err != nil {
				t.Fatal(err)
			}
			text := logs.String()
			if !strings.Contains(text, "diagnostic-start") {
				t.Errorf("missing fallback/message: %s", text)
			}
			for _, forbidden := range []string{"bearer-value", "header-value", "signature-value", "query-value", "user:pass", "hidden-header", "END-MARKER", "\r"} {
				if strings.Contains(text, forbidden) {
					t.Errorf("unsafe diagnostic contains %q", forbidden)
				}
			}
			for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
				if _, err := time.Parse("2006/01/02 15:04:05", line[:min(19, len(line))]); err != nil {
					t.Errorf("diagnostic spans lines: %q", line)
				}
			}
		})
	}
}

func TestCollectSplitsByDimensionAndExportsCount(t *testing.T) {
	fake := &fakeAzure{}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	sc.C = &config.Config{
		ActiveDirectoryAuthorityURL: srv.URL + "/",
		ResourceManagerURL:          srv.URL + "/",
		Credentials:                 config.Credentials{SubscriptionID: "sub", TenantID: "tenant", ClientID: "client", ClientSecret: "secret"},
		Targets: []config.Target{{
			Resource: "/resourceGroups/rg/providers/Microsoft.EventHub/namespaces/demo",
			Metrics: []config.Metric{
				{Name: "IncomingMessages", Aggregations: []string{"Total", "Count"}, Dimensions: []string{"EntityName"}, Top: 50},
				{Name: "OutgoingMessages", Aggregations: []string{"Total", "Count"}, Dimensions: []string{"EntityName"}, Top: 50},
				{Name: "ActiveConnections", Aggregations: []string{"Total", "Count"}},
			},
		}},
	}
	ac = NewAzureClient()
	ac.APIVersions = APIVersionMap{"Microsoft.EventHub/namespaces": "2024-01-01"}

	reg := prometheus.NewRegistry()
	reg.MustRegister(&Collector{})
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("scrape failed: %v", err)
	}

	if len(fake.metricRequests) != 2 {
		t.Fatalf("want 2 metric requests (split by dimensions), got %d: %v", len(fake.metricRequests), fake.metricRequests)
	}
	for _, u := range fake.metricRequests {
		q := u.Query()
		if got := q.Get("aggregation"); got != "Total,Count" {
			t.Errorf("%s: aggregation = %q, want Total,Count", q.Get("metricnames"), got)
		}
		switch q.Get("metricnames") {
		case "IncomingMessages,OutgoingMessages":
			if q.Get("$filter") != "EntityName eq '*'" || q.Get("top") != "50" || q.Get("api-version") != "2019-07-01" {
				t.Errorf("dimension request query = %v", q)
			}
		case "ActiveConnections":
			if _, ok := q["$filter"]; ok || q.Get("api-version") != "2018-01-01" {
				t.Errorf("plain request query = %v", q)
			}
		default:
			t.Errorf("unexpected request %v", u)
		}
	}

	resource := "resource_group=rg,resource_name=demo,resource_type=Microsoft.EventHub/namespaces"
	hubA := "dimension_entityname=hub-a," + resource
	hubB := "dimension_entityname=hub-b," + resource
	checks := map[string]map[string]float64{
		"incomingmessages_count_count":  {hubA: 4, hubB: 1},
		"incomingmessages_count_total":  {hubA: 40, hubB: 5},
		"activeconnections_count_count": {resource: 3},
		"activeconnections_count_total": {resource: 30},
	}
	for name, want := range checks {
		got := seriesByLabels(t, families, name)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s\ngot:  %v\nwant: %v", name, got, want)
		}
	}
	if got := seriesByLabels(t, families, "outgoingmessages_count_total"); got != nil {
		t.Errorf("a metric without time series must not be exported, got %v", got)
	}
}
