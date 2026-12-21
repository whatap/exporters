package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whatap/oci_metrics_exporter/config"
	"github.com/whatap/oci_metrics_exporter/model"
)

func TestParseOptions(t *testing.T) {
	o, err := parseOptions(nil, io.Discard)
	if err != nil || o.configFile != defaultConfigFile || o.listenAddress != "" || o.checkConfig || o.listMetrics || o.showVersion {
		t.Fatalf("defaults: %+v, %v", o, err)
	}
	o, err = parseOptions([]string{"-config.file", "/etc/x.yml", "-web.listen-address", "127.0.0.1:9999", "-list.metrics"}, io.Discard)
	if err != nil || o.configFile != "/etc/x.yml" || o.listenAddress != "127.0.0.1:9999" || !o.listMetrics {
		t.Fatalf("flags: %+v, %v", o, err)
	}
	if _, err = parseOptions([]string{"extra"}, io.Discard); err == nil {
		t.Fatal("positional argument accepted")
	}
	if _, err = parseOptions([]string{"-config.check", "-list.metrics"}, io.Discard); err == nil {
		t.Fatal("-config.check with -list.metrics accepted")
	}
	if _, err = parseOptions([]string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-h: %v", err)
	}
}

func TestVersionLine(t *testing.T) {
	if got := versionLine(); !strings.HasPrefix(got, "oci_metrics_exporter version ") {
		t.Fatalf("version line %q", got)
	}
}

func TestRunRejectsMissingConfig(t *testing.T) {
	err := run(context.Background(), options{configFile: t.TempDir() + "/absent.yml"}, io.Discard, log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("missing config accepted")
	}
}

type fakeRefresher struct {
	calls   atomic.Int64
	fail    atomic.Bool
	blocked chan struct{} // when set, Refresh waits for its context
}

func (f *fakeRefresher) Refresh(ctx context.Context) error {
	f.calls.Add(1)
	if f.blocked != nil {
		<-ctx.Done()
		return ctx.Err()
	}
	if f.fail.Load() {
		return errors.New("collector: 1 of 1 jobs failed (job 1: request failed)")
	}
	return nil
}

func (f *fakeRefresher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, "oci_exporter_streams 0\n")
}

func TestServeRefreshesAndStopsOnCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncWriter{w: &bytes.Buffer{}}
	logger := log.New(logs, "", 0)
	f := &fakeRefresher{}
	f.fail.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, f, 20*time.Millisecond, time.Second, logger) }()

	base := "http://" + ln.Addr().String()
	body := get(t, base+"/metrics")
	if body != "oci_exporter_streams 0\n" {
		t.Fatalf("/metrics body %q", body)
	}
	if got := get(t, base+"/healthz"); got != "ok\n" {
		t.Fatalf("/healthz body %q", got)
	}
	waitFor(t, func() bool { return f.calls.Load() >= 3 })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop after cancel")
	}
	if _, err := http.Get(base + "/metrics"); err == nil {
		t.Fatal("listener still open after shutdown")
	}
	if !strings.Contains(logs.String(), "refresh failed") {
		t.Fatalf("failed refresh was not logged: %q", logs.String())
	}
}

func TestRefreshLoopAppliesTimeout(t *testing.T) {
	f := &fakeRefresher{blocked: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		refreshLoop(ctx, f, 10*time.Millisecond, 30*time.Millisecond, log.New(io.Discard, "", 0))
	}()
	// Every round blocks until its own timeout, so more than one call proves
	// that the per-round deadline ends a stuck round.
	waitFor(t, func() bool { return f.calls.Load() >= 2 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh loop did not stop after cancel")
	}
}

func TestServeReturnsListenerError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close() // Serve fails at once on a closed listener
	done := make(chan error, 1)
	go func() {
		done <- serve(context.Background(), ln, &fakeRefresher{}, time.Hour, time.Second, log.New(io.Discard, "", 0))
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed listener did not produce an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve hung on a failed listener")
	}
}

type fakeAPI struct {
	refs []model.MetricRef
	err  error
	seen []string
}

func (f *fakeAPI) Summarize(context.Context, model.Query) ([]model.Stream, error) {
	return nil, errors.New("not used")
}

func (f *fakeAPI) ListMetrics(_ context.Context, region, compartmentID, namespace string, inSubtree bool) ([]model.MetricRef, error) {
	f.seen = append(f.seen, region+" "+namespace)
	return f.refs, f.err
}

const fakeCompartment = "ocid1.compartment.oc1..exampleuniqueid"

func TestListMetricsPrintsNamesWithoutOCIDs(t *testing.T) {
	api := &fakeAPI{refs: []model.MetricRef{
		{Namespace: "oci_computeagent", Name: "CpuUtilization", CompartmentID: fakeCompartment, Dimensions: map[string]string{"resourceId": "a"}},
		{Namespace: "oci_computeagent", Name: "CpuUtilization", CompartmentID: fakeCompartment, Dimensions: map[string]string{"resourceId": "b"}},
		{Namespace: "oci_computeagent", Name: "DiskBytesRead", CompartmentID: fakeCompartment},
	}}
	targets := []config.Target{{
		Regions:         []string{"ap-seoul-1", "ap-chuncheon-1"},
		CompartmentOCID: fakeCompartment,
		Namespace:       "oci_computeagent",
		Metrics:         []config.Metric{{Name: "CpuUtilization", Statistics: []string{"mean"}}, {Name: "MemoryUtilization", Statistics: []string{"mean"}}},
	}}
	var out bytes.Buffer
	if err := listMetrics(context.Background(), api, targets, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"target 1 region ap-seoul-1 namespace oci_computeagent: 2 metric names\n",
		"target 1 region ap-chuncheon-1 namespace oci_computeagent: 2 metric names\n",
		"  * CpuUtilization                           streams=2\n",
		"    DiskBytesRead                            streams=1\n",
		"  ! MemoryUtilization                        configured but not reported by OCI\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "ocid1.") {
		t.Fatalf("output shows an OCID:\n%s", got)
	}
	if len(api.seen) != 2 {
		t.Fatalf("ListMetrics calls: %v", api.seen)
	}
}

func TestListMetricsFiltersResourceGroupAndReportsErrors(t *testing.T) {
	api := &fakeAPI{refs: []model.MetricRef{
		{Name: "A", ResourceGroup: "keep"},
		{Name: "B", ResourceGroup: "other"},
	}}
	targets := []config.Target{{Regions: []string{"ap-seoul-1"}, CompartmentOCID: fakeCompartment, Namespace: "custom_ns", ResourceGroup: "keep"}}
	var out bytes.Buffer
	if err := listMetrics(context.Background(), api, targets, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, ": 1 metric names\n") || strings.Contains(got, " B ") {
		t.Fatalf("resource group filter not applied:\n%s", got)
	}
	api.err = errors.New("ociapi: ListMetrics: HTTP 401 (NotAuthenticated)")
	err := listMetrics(context.Background(), api, targets, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "target 1 (ap-seoul-1, custom_ns)") || strings.Contains(err.Error(), "ocid1.") {
		t.Fatalf("error %v", err)
	}
}

// syncWriter lets the test read the log buffer while the server still writes.
type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (s *syncWriter) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.String()
}

func get(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %v", url, resp.StatusCode, err)
	}
	return string(b)
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached in 5s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
