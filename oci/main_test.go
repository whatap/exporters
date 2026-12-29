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
	go func() {
		done <- serve(ctx, ln, f, schedule{interval: 20 * time.Millisecond, timeout: time.Second}, logger)
	}()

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
		refreshLoop(ctx, f, schedule{interval: 10 * time.Millisecond, timeout: 30 * time.Millisecond}, log.New(io.Discard, "", 0))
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

// The start time of the process must not decide how old a published point is:
// every later round begins just after the moment its window can move on.
func TestNextRefreshFollowsTheClock(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, "2026-12-29T"+s+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	five := schedule{interval: 5 * time.Minute, delay: 3 * time.Minute}
	for _, c := range []struct {
		name string
		s    schedule
		now  string
		want string
	}{
		{"middle of a round", five, "01:10:26", "01:13:03"},
		{"just before the window moves", five, "01:12:59.9", "01:13:03"},
		{"at the moment the window moves", five, "01:13:00", "01:18:03"},
		{"inside the margin", five, "01:13:01", "01:18:03"},
		{"right after a round began", five, "01:13:03", "01:18:03"},
		{"a round that ran past the next start", five, "01:18:40", "01:23:03"},
		{"delay longer than the interval", schedule{interval: 5 * time.Minute, delay: 12 * time.Minute}, "01:10:00", "01:12:03"},
		{"no delay", schedule{interval: 5 * time.Minute}, "01:10:26", "01:15:03"},
		{"one minute", schedule{interval: time.Minute, delay: 3 * time.Minute}, "01:10:26", "01:11:00.6"},
		{"one hour", schedule{interval: time.Hour, delay: 3 * time.Minute}, "01:10:26", "02:03:36"},
	} {
		if got := c.s.next(at(c.now)); !got.Equal(at(c.want)) {
			t.Errorf("%s: next(%s) = %s, want %s", c.name, c.now, got.Format("15:04:05.999"), c.want)
		}
	}
}

// started may lie far from the current wall clock when the clock was set during
// the round. The wait must depend on the round alone.
func TestWaitIgnoresAClockSetDuringTheRound(t *testing.T) {
	s := schedule{interval: 5 * time.Minute, delay: 3 * time.Minute, timeout: time.Minute}
	base := time.Date(2026, 12, 29, 1, 11, 14, 0, time.UTC) // 1m49s before 01:13:03
	for _, clock := range []time.Duration{0, time.Hour, 9 * time.Hour, -time.Hour} {
		started := base.Add(clock)
		if got, want := s.wait(started, 3*time.Second), time.Minute+46*time.Second; got != want {
			t.Errorf("clock %s: wait %s, want %s", clock, got, want)
		}
	}
	for sec := 0; sec < 600; sec++ {
		started := base.Add(time.Duration(sec) * time.Second)
		if got := s.wait(started, 0); got <= 0 || got > s.interval+s.interval/100 {
			t.Fatalf("round begun at %s: wait %s", started.Format("15:04:05"), got)
		}
	}
	if got := s.wait(time.Date(2026, 12, 29, 1, 12, 58, 0, time.UTC), 7*time.Second); got > 0 {
		t.Errorf("window moved during the round: wait %s, want none", got)
	}
}

func TestScheduleTakesEverySettingFromTheConfig(t *testing.T) {
	got := scheduleOf(&config.Config{Interval: 5 * time.Minute, Delay: 3 * time.Minute, Timeout: 2 * time.Minute})
	if want := (schedule{interval: 5 * time.Minute, delay: 3 * time.Minute, timeout: 2 * time.Minute}); got != want {
		t.Fatalf("schedule %+v, want %+v", got, want)
	}
}

func TestRefreshLoopStartsRoundsOnTheClock(t *testing.T) {
	s := schedule{interval: 200 * time.Millisecond, delay: 70 * time.Millisecond, timeout: time.Second}
	f := &timedRefresher{}
	// Start three quarters into an interval, where a free-running ticker would stay.
	for into(time.Now(), s) < s.interval*3/4 {
		time.Sleep(time.Millisecond)
	}
	runLoop(t, f, s, 5)
	for i, at := range f.times()[1:5] { // the first round runs at once
		if late := into(at, s); late > s.interval/2 {
			t.Errorf("round %d began %s after the window moved", i+2, late)
		}
	}
}

// A long-running loop must read every window exactly once, also when rounds
// fail, and give every round a deadline of its own.
func TestRefreshLoopReadsEveryWindowOnce(t *testing.T) {
	for name, failure := range map[string]error{"ok": nil, "failing": errors.New("request failed")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := schedule{interval: 300 * time.Millisecond, delay: 70 * time.Millisecond, timeout: 150 * time.Millisecond}
			f := &timedRefresher{err: failure}
			runLoop(t, f, s, 5)
			rounds := f.times()
			single := 0
			for i := 1; i < len(rounds); i++ {
				switch windowOf(rounds[i], s) - windowOf(rounds[i-1], s) {
				case 0:
					t.Errorf("round %d read the window of round %d again", i+1, i)
				case 1:
					single++
				}
			}
			if single == 0 { // a busy machine may skip some, never all
				t.Error("every round skipped a window")
			}
			for i, left := range f.left {
				if left <= 0 || left > s.timeout {
					t.Errorf("round %d had %s left, want up to %s", i+1, left, s.timeout)
				}
			}
		})
	}
}

// A round that begins just before the window moves and ends after it must not
// hide the new window until the next interval.
func TestRefreshLoopReadsTheWindowThatMovedDuringARound(t *testing.T) {
	s := schedule{interval: time.Second, delay: 70 * time.Millisecond, timeout: 900 * time.Millisecond}
	f := &timedRefresher{hold: 200 * time.Millisecond}
	for into(time.Now(), s) < 900*time.Millisecond {
		time.Sleep(time.Millisecond)
	}
	runLoop(t, f, s, 2)
	at := f.times()
	if got := windowOf(at[1], s) - windowOf(at[0], s); got != 1 {
		t.Fatalf("second round came %d windows after the first, want 1", got)
	}
}

func TestSettingsReachTheClientAndTheCollector(t *testing.T) {
	cfg := &config.Config{Interval: time.Hour, Delay: 7 * time.Minute, Timeout: time.Minute, MaxRequestsPerSecond: 2}
	c := collectorOptions(cfg)
	if c.Interval != time.Hour || c.Delay != 7*time.Minute || c.Version != version {
		t.Errorf("collector options %+v", c)
	}
	if a := clientOptions(cfg, nil); a.MaxRequestsPerSecond != 2 {
		t.Errorf("client options %+v", a)
	}
}

func runLoop(t *testing.T, f *timedRefresher, s schedule, rounds int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		refreshLoop(ctx, f, s, log.New(io.Discard, "", 0))
	}()
	waitFor(t, func() bool { return len(f.times()) >= rounds })
	cancel()
	<-done
}

func windowOf(at time.Time, s schedule) int64 {
	return at.Add(-s.delay).UnixNano() / int64(s.interval)
}

// into returns how long ago the query window last moved.
func into(at time.Time, s schedule) time.Duration {
	return time.Duration(at.Add(-s.delay).UnixNano() % int64(s.interval))
}

type timedRefresher struct {
	fakeRefresher
	err  error
	hold time.Duration // how long every round takes
	mu   sync.Mutex
	at   []time.Time
	left []time.Duration // time to the deadline at the start of the round
}

func (f *timedRefresher) Refresh(ctx context.Context) error {
	f.mu.Lock()
	now := time.Now()
	deadline, _ := ctx.Deadline()
	f.at = append(f.at, now)
	f.left = append(f.left, deadline.Sub(now))
	f.mu.Unlock()
	time.Sleep(f.hold)
	return f.err
}

func (f *timedRefresher) times() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.at...)
}

func TestServeReturnsListenerError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close() // Serve fails at once on a closed listener
	done := make(chan error, 1)
	go func() {
		done <- serve(context.Background(), ln, &fakeRefresher{}, schedule{interval: time.Hour, timeout: time.Second}, log.New(io.Discard, "", 0))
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
