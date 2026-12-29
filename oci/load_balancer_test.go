package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/whatap/oci_metrics_exporter/collector"
	"github.com/whatap/oci_metrics_exporter/config"
	"github.com/whatap/oci_metrics_exporter/ociapi"
)

// Drive the example through signed HTTP to the public scrape handler. No
// credentials or account access are required: the TLS peer is local.
func TestLoadBalancerExample(t *testing.T) {
	cfg, err := config.Load("config.example.yml")
	if err != nil {
		t.Fatal(err)
	}
	jobs := cfg.Jobs()
	if len(jobs) != 5 || cfg.ListenAddress != "127.0.0.1:9108" {
		t.Fatal("unexpected number of lookups or exposed listener")
	}
	signer, pub := newTestSigner(t)
	check := fakeTelemetry{pub: pub}
	stub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := check.verify(r)
		if err != nil || r.URL.Path != "/20180401/metrics/actions/summarizeMetricsData" || p["namespace"] != "oci_lbaas" || p["resolution"] != "5m" {
			t.Error("unexpected or unsigned request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		query, _ := p["query"].(string)
		metric, _, ok := strings.Cut(query, "[5m].")
		if !ok || strings.Contains(query, "grouping") {
			t.Error("must preserve one stream per backend set")
		}
		streams := []map[string]any{}
		for _, backend := range []string{"one", "two"} {
			streams = append(streams, map[string]any{
				"name": metric, "compartmentId": itCompartment, "namespace": "oci_lbaas",
				"dimensions":           map[string]string{"resourceId": "example", "lbName": "demo", "backendSetName": backend},
				"aggregatedDatapoints": []map[string]any{{"timestamp": "2025-01-01T00:05:00Z", "value": 7}},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(streams); err != nil {
			t.Error("write response")
		}
	}))
	defer stub.Close()
	api, err := ociapi.New(ociapi.Options{
		Signer: signer, Endpoint: func(string) string { return stub.URL }, HTTPClient: stub.Client(),
		MaxRetries: -1, Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	col, err := collector.New(api, jobs, collector.Options{
		Interval: cfg.Interval, Delay: cfg.Delay,
		Now: func() time.Time { return time.Date(2025, 1, 1, 0, 13, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := col.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	col.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "oci_exporter_streams 10\n") {
		t.Fatal("expected ten samples")
	}
	for _, name := range []string{"http_responses4xx_sum", "http_responses4xx_max", "http_responses5xx_sum", "http_responses5xx_max", "un_healthy_backend_servers_mean"} {
		if strings.Count(body, "\noci_lbaas_"+name+"{") != 2 {
			t.Errorf("missing service or backend dimension for %s", name)
		}
	}
	for _, b := range []string{"one", "two"} {
		if strings.Count(body, `backend_set_name="`+b+`"`) != 5 {
			t.Error("aggregated two backend sets into one")
		}
	}
}
