package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"mime"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/whatap/oci_metrics_exporter/model"
)

const (
	fakeCompartment = "ocid1.compartment.oc1..exampleuniqueid"
	fakeRegion      = "ap-seoul-1"
	fakeVersion     = "1.2.3"

	cpuName = "oci_computeagent_cpu_utilization_mean"
	memName = "oci_computeagent_memory_utilization_mean"
)

// The clock of most tests. With Interval 5m and Delay 3m the round's window is
// [03:55:00, 04:05:00) UTC. 04:00:00 UTC is 1797480000 seconds after the epoch.
var (
	fixedNow = time.Date(2026, 12, 17, 4, 8, 30, 500_000_000, time.UTC)
	winStart = time.Date(2026, 12, 17, 3, 55, 0, 0, time.UTC)
	inWindow = time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	winEnd   = time.Date(2026, 12, 17, 4, 5, 0, 0, time.UTC)
)

var (
	cpuJob = model.Job{Region: fakeRegion, CompartmentID: fakeCompartment, Namespace: "oci_computeagent", Metric: "CpuUtilization", Statistic: "mean"}
	memJob = model.Job{Region: fakeRegion, CompartmentID: fakeCompartment, Namespace: "oci_computeagent", Metric: "MemoryUtilization", Statistic: "mean"}
)

var _ http.Handler = (*Collector)(nil)

// ---------------------------------------------------------------------------
// Fakes and helpers
// ---------------------------------------------------------------------------

type summarizeFunc func(ctx context.Context, q model.Query) ([]model.Stream, error)

// fakeAPI is a model.API without network. It records every query and answers
// Summarize from fn.
type fakeAPI struct {
	mu        sync.Mutex
	fn        summarizeFunc
	queries   []model.Query
	listCalls int
}

func (f *fakeAPI) Summarize(ctx context.Context, q model.Query) ([]model.Stream, error) {
	f.mu.Lock()
	f.queries = append(f.queries, q)
	fn := f.fn
	f.mu.Unlock()
	if fn == nil {
		return nil, errors.New("fakeAPI: no answer configured")
	}
	return fn(ctx, q)
}

func (f *fakeAPI) ListMetrics(context.Context, string, string, string, bool) ([]model.MetricRef, error) {
	f.mu.Lock()
	f.listCalls++
	f.mu.Unlock()
	return nil, errors.New("fakeAPI: ListMetrics is not used by the collector")
}

func (f *fakeAPI) set(fn summarizeFunc) {
	f.mu.Lock()
	f.fn = fn
	f.mu.Unlock()
}

func (f *fakeAPI) recorded() []model.Query {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Query(nil), f.queries...)
}

// answer is what the fake returns for one job.
type answer struct {
	streams []model.Stream
	err     error
}

// answers looks a query up by "<Metric>.<Statistic>". A query without an entry fails.
func answers(m map[string]answer) summarizeFunc {
	return func(_ context.Context, q model.Query) ([]model.Stream, error) {
		a, ok := m[q.Metric+"."+q.Statistic]
		if !ok {
			return nil, fmt.Errorf("fakeAPI: unexpected query %s.%s", q.Metric, q.Statistic)
		}
		return a.streams, a.err
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func pt(at time.Time, v float64) model.Point { return model.Point{Time: at, Value: v} }

// stream is a stream of fakeCompartment with the single dimension resourceId.
func stream(resourceID string, points ...model.Point) model.Stream {
	return model.Stream{
		CompartmentID: fakeCompartment,
		Dimensions:    map[string]string{"resourceId": resourceID},
		Points:        points,
	}
}

// line is the sample line expected for a stream made by stream() under cpuJob
// or memJob.
func line(name, resourceID, value string, at time.Time) string {
	return name + `{region="` + fakeRegion + `",compartment_id="` + fakeCompartment + `",resource_id="` + resourceID + `"} ` +
		value + " " + strconv.FormatInt(at.UnixMilli(), 10)
}

// jobErrorSeries is the oci_exporter_job_error series of a job as the contract
// defines it: region, namespace, metric, statistic.
func jobErrorSeries(j model.Job) string {
	return `oci_exporter_job_error{region="` + j.Region + `",namespace="` + j.Namespace +
		`",metric="` + j.Metric + `",statistic="` + j.Statistic + `"}`
}

func testOptions() Options {
	return Options{
		Interval: 5 * time.Minute,
		Delay:    3 * time.Minute,
		Now:      func() time.Time { return fixedNow },
		Version:  fakeVersion,
	}
}

func newCollector(t *testing.T, api model.API, jobs ...model.Job) *Collector {
	t.Helper()
	c, err := New(api, jobs, testOptions())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// render returns the output of WriteMetrics after checking that it is well formed.
func render(t *testing.T, c *Collector) string {
	t.Helper()
	var b bytes.Buffer
	if err := c.WriteMetrics(&b); err != nil {
		t.Fatalf("WriteMetrics: %v", err)
	}
	if err := checkFormat(b.String()); err != nil {
		t.Fatalf("malformed output: %v\n%s", err, b.String())
	}
	return b.String()
}

// sampleLines returns the lines of text that are not comments.
func sampleLines(text string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// ociLines returns the sample lines that are not the exporter's own metrics.
func ociLines(text string) []string {
	var out []string
	for _, l := range sampleLines(text) {
		if !strings.HasPrefix(l, "oci_exporter_") {
			out = append(out, l)
		}
	}
	return out
}

// lookup returns the text after "<series> " of the single sample line that
// starts with it. ok is false when there is no such line or more than one.
func lookup(text, series string) (value string, ok bool) {
	n := 0
	for _, l := range sampleLines(text) {
		if rest, found := strings.CutPrefix(l, series+" "); found {
			value = rest
			n++
		}
	}
	return value, n == 1
}

func wantValue(t *testing.T, text, series, want string) {
	t.Helper()
	got, ok := lookup(text, series)
	if !ok {
		t.Errorf("want exactly one sample %s in:\n%s", series, text)
		return
	}
	if got != want {
		t.Errorf("%s = %s, want %s", series, got, want)
	}
}

func wantOCILines(t *testing.T, text string, want ...string) {
	t.Helper()
	if got := ociLines(text); !slices.Equal(got, want) {
		t.Errorf("OCI samples differ\n got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func wantNoSubstring(t *testing.T, what, text string, forbidden ...string) {
	t.Helper()
	for _, s := range forbidden {
		if strings.Contains(text, s) {
			t.Errorf("%s contains %q:\n%s", what, s, text)
		}
	}
}

var (
	metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNameRE  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

type parsedSample struct {
	name   string
	raw    string      // text between the braces, "" without labels
	labels [][2]string // in output order, values unescaped
	value  float64
	ts     string // "" without timestamp
}

// parseLabels reads `name="value",...}` and returns the offset of the closing brace.
func parseLabels(s string) (end int, pairs [][2]string, err error) {
	i := 0
	for {
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			return 0, nil, errors.New("label without =")
		}
		name := s[i : i+eq]
		if !labelNameRE.MatchString(name) || strings.HasPrefix(name, "__") {
			return 0, nil, fmt.Errorf("invalid label name %q", name)
		}
		for _, p := range pairs {
			if p[0] == name {
				return 0, nil, fmt.Errorf("label %q appears twice", name)
			}
		}
		i += eq + 1
		if i >= len(s) || s[i] != '"' {
			return 0, nil, fmt.Errorf("label %q has no quoted value", name)
		}
		i++
		var val strings.Builder
		closed := false
		for i < len(s) && !closed {
			switch ch := s[i]; ch {
			case '\\':
				if i+1 >= len(s) {
					return 0, nil, fmt.Errorf("label %q ends inside an escape", name)
				}
				switch s[i+1] {
				case '\\':
					val.WriteByte('\\')
				case '"':
					val.WriteByte('"')
				case 'n':
					val.WriteByte('\n')
				default:
					return 0, nil, fmt.Errorf("label %q has the invalid escape \\%c", name, s[i+1])
				}
				i += 2
			case '"':
				closed = true
				i++
			default:
				val.WriteByte(ch)
				i++
			}
		}
		if !closed {
			return 0, nil, fmt.Errorf("label %q has an unterminated value", name)
		}
		pairs = append(pairs, [2]string{name, val.String()})
		switch {
		case i < len(s) && s[i] == ',':
			i++
		case i < len(s) && s[i] == '}':
			return i, pairs, nil
		default:
			return 0, nil, fmt.Errorf("unexpected text after label %q", name)
		}
	}
}

func parseSample(l string) (parsedSample, error) {
	var s parsedSample
	i := strings.IndexAny(l, "{ ")
	if i <= 0 {
		return s, errors.New("no metric name")
	}
	s.name = l[:i]
	if !metricNameRE.MatchString(s.name) {
		return s, fmt.Errorf("invalid metric name %q", s.name)
	}
	rest := l[i:]
	if rest[0] == '{' {
		end, pairs, err := parseLabels(rest[1:])
		if err != nil {
			return s, err
		}
		s.raw, s.labels = rest[1:1+end], pairs
		rest = rest[end+2:]
	}
	if !strings.HasPrefix(rest, " ") {
		return s, errors.New("no space in front of the value")
	}
	fields := strings.Split(rest[1:], " ")
	if len(fields) > 2 {
		return s, errors.New("too many fields")
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return s, fmt.Errorf("value %q is not a finite number", fields[0])
	}
	s.value = v
	if len(fields) == 2 {
		if _, err := strconv.ParseInt(fields[1], 10, 64); err != nil {
			return s, fmt.Errorf("timestamp %q is not an integer", fields[1])
		}
		s.ts = fields[1]
	}
	return s, nil
}

// parseText checks the structure every rendered snapshot must have and
// returns its samples: valid UTF-8, a HELP line and a TYPE gauge line in front
// of every family, families in ascending name order, every sample under its
// own family, valid and unique label names, unique series, a finite value and
// an optional integer timestamp.
func parseText(text string) ([]parsedSample, error) {
	if !utf8.ValidString(text) {
		return nil, errors.New("not valid UTF-8")
	}
	if !strings.HasSuffix(text, "\n") {
		return nil, errors.New("does not end with a newline")
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	var out []parsedSample
	family, previous := "", ""
	series := make(map[string]bool)
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if rest, ok := strings.CutPrefix(l, "# HELP "); ok {
			name, _, _ := strings.Cut(rest, " ")
			if !metricNameRE.MatchString(name) {
				return nil, fmt.Errorf("line %d: invalid family name %q", i+1, name)
			}
			if name <= previous {
				return nil, fmt.Errorf("line %d: family %s does not sort after %s", i+1, name, previous)
			}
			if i+1 >= len(lines) || lines[i+1] != "# TYPE "+name+" gauge" {
				return nil, fmt.Errorf("line %d: HELP of %s is not followed by its TYPE gauge line", i+1, name)
			}
			family, previous = name, name
			i++
			continue
		}
		if strings.HasPrefix(l, "#") {
			return nil, fmt.Errorf("line %d: unexpected comment %q", i+1, l)
		}
		s, err := parseSample(l)
		if err != nil {
			return nil, fmt.Errorf("line %d: %v: %q", i+1, err, l)
		}
		if s.name != family {
			return nil, fmt.Errorf("line %d: sample of %s under family %q", i+1, s.name, family)
		}
		key := s.name + "{" + s.raw + "}"
		if series[key] {
			return nil, fmt.Errorf("line %d: series %s appears twice", i+1, key)
		}
		series[key] = true
		out = append(out, s)
	}
	return out, nil
}

func checkFormat(text string) error {
	_, err := parseText(text)
	return err
}

// The checker guards every other test, so prove that it rejects broken text.
func TestCheckFormat(t *testing.T) {
	good := "# HELP a help\n# TYPE a gauge\na{x=\"1\",y=\"q\\\"\\\\\\n\"} 1.5 1700000000000\na 2\n# HELP b help\n# TYPE b gauge\nb 0\n"
	samples, err := parseText(good)
	if err != nil {
		t.Fatalf("valid text rejected: %v", err)
	}
	if len(samples) != 3 || samples[0].labels[1][1] != "q\"\\\n" || samples[0].ts != "1700000000000" || samples[1].ts != "" {
		t.Fatalf("valid text parsed wrongly: %+v", samples)
	}
	bad := map[string]string{
		"empty output":             "",
		"no trailing newline":      "# HELP a help\n# TYPE a gauge\na 1",
		"families out of order":    "# HELP b help\n# TYPE b gauge\nb 1\n# HELP a help\n# TYPE a gauge\na 1\n",
		"family twice":             "# HELP a help\n# TYPE a gauge\na 1\n# HELP a help\n# TYPE a gauge\n",
		"missing TYPE":             "# HELP a help\na 1\n",
		"TYPE counter":             "# HELP a help\n# TYPE a counter\na 1\n",
		"sample without family":    "a 1\n",
		"sample under wrong name":  "# HELP a help\n# TYPE a gauge\nb 1\n",
		"raw newline in a value":   "# HELP a help\n# TYPE a gauge\na{x=\"1\n2\"} 1\n",
		"unescaped quote":          "# HELP a help\n# TYPE a gauge\na{x=\"1\"2\"} 1\n",
		"invalid escape":           "# HELP a help\n# TYPE a gauge\na{x=\"\\t\"} 1\n",
		"label name with a digit":  "# HELP a help\n# TYPE a gauge\na{1x=\"1\"} 1\n",
		"reserved label name":      "# HELP a help\n# TYPE a gauge\na{__x=\"1\"} 1\n",
		"label twice":              "# HELP a help\n# TYPE a gauge\na{x=\"1\",x=\"2\"} 1\n",
		"series twice":             "# HELP a help\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"1\"} 2\n",
		"NaN value":                "# HELP a help\n# TYPE a gauge\na NaN\n",
		"infinite value":           "# HELP a help\n# TYPE a gauge\na +Inf\n",
		"value is not a number":    "# HELP a help\n# TYPE a gauge\na one\n",
		"fractional timestamp":     "# HELP a help\n# TYPE a gauge\na 1 1.5\n",
		"three fields":             "# HELP a help\n# TYPE a gauge\na 1 2 3\n",
		"empty line":               "# HELP a help\n# TYPE a gauge\n\na 1\n",
		"invalid UTF-8":            "# HELP a help\n# TYPE a gauge\na{x=\"\xff\"} 1\n",
		"stray comment":            "# HELP a help\n# TYPE a gauge\n# EOF\n",
		"missing closing brace":    "# HELP a help\n# TYPE a gauge\na{x=\"1\" 1\n",
		"missing value":            "# HELP a help\n# TYPE a gauge\na{x=\"1\"}\n",
		"invalid metric name":      "# HELP a help\n# TYPE a gauge\na-b 1\n",
		"invalid family name":      "# HELP a-b help\n# TYPE a-b gauge\n",
		"unterminated label value": "# HELP a help\n# TYPE a gauge\na{x=\"1} 1\n",
	}
	for name, text := range bad {
		if err := checkFormat(text); err == nil {
			t.Errorf("%s: accepted %q", name, text)
		}
	}
}

// ---------------------------------------------------------------------------
// (1) MetricName, (2) LabelName
// ---------------------------------------------------------------------------

func TestMetricName(t *testing.T) {
	tests := []struct{ namespace, metric, statistic, want string }{
		// The contract's example.
		{"oci_computeagent", "CpuUtilization", "mean", "oci_computeagent_cpu_utilization_mean"},
		{"oci_computeagent", "MemoryUtilization", "max", "oci_computeagent_memory_utilization_max"},
		// A namespace without the oci_ prefix still gets exactly one.
		{"custom_app", "QueueDepth", "sum", "oci_custom_app_queue_depth_sum"},
		{"batch", "latency", "min", "oci_batch_latency_min"},
		// Only a leading oci_ is removed.
		{"app_oci_edge", "Hits", "count", "oci_app_oci_edge_hits_count"},
		// Acronyms and capitalised words.
		{"oci_lbaas", "HTTPCode", "count", "oci_lbaas_http_code_count"},
		{"oci_lbaas", "HttpRequests", "rate", "oci_lbaas_http_requests_rate"},
		{"oci_vcn", "BytesToIgw", "sum", "oci_vcn_bytes_to_igw_sum"},
		{"oci_vcn", "VnicToNetworkBytes", "sum", "oci_vcn_vnic_to_network_bytes_sum"},
		{"oci_blockstore", "IOPS", "max", "oci_blockstore_iops_max"},
		{"oci_blockstore", "DiskIOPSRead", "mean", "oci_blockstore_disk_iops_read_mean"},
		{"oci_computeagent", "CPUUtilization", "mean", "oci_computeagent_cpu_utilization_mean"},
		{"oci_computeagent", "already_snake_case", "mean", "oci_computeagent_already_snake_case_mean"},
		// Percentile statistics stay as written, reduced to [a-z0-9_].
		{"oci_computeagent", "CpuUtilization", "p95", "oci_computeagent_cpu_utilization_p95"},
		{"oci_computeagent", "CpuUtilization", "p99.9", "oci_computeagent_cpu_utilization_p99_9"},
		{"oci_computeagent", "CpuUtilization", "p50", "oci_computeagent_cpu_utilization_p50"},
		// Lowercased, other characters become "_", runs of "_" collapse.
		{"OCI_ComputeAgent", "CpuUtilization", "MEAN", "oci_computeagent_cpu_utilization_mean"},
		{"oci_my-ns.v2", "Disk Read--Bytes", "mean", "oci_my_ns_v2_disk_read_bytes_mean"},
		{"oci__double", "A__B", "mean", "oci_double_a_b_mean"},
		{" oci_padded ", "_Leading", "mean_", "oci_padded_leading_mean"},
		// A part without a usable character gives no name.
		{"", "CpuUtilization", "mean", ""},
		{"oci_computeagent", "", "mean", ""},
		{"oci_computeagent", "CpuUtilization", "", ""},
		{"", "", "", ""},
		{"---", "CpuUtilization", "mean", ""},
		{"oci_computeagent", "!!!", "mean", ""},
		{"oci_computeagent", "CpuUtilization", "()", ""},
		{"oci_computeagent", "한글", "mean", ""},
	}
	valid := regexp.MustCompile(`^oci_[a-z0-9]+(_[a-z0-9]+)*$`)
	for _, tc := range tests {
		got := MetricName(tc.namespace, tc.metric, tc.statistic)
		if got != tc.want {
			t.Errorf("MetricName(%q, %q, %q) = %q, want %q", tc.namespace, tc.metric, tc.statistic, got, tc.want)
		}
		if got != "" && !valid.MatchString(got) {
			t.Errorf("MetricName(%q, %q, %q) = %q is not a collapsed [a-z0-9_] name", tc.namespace, tc.metric, tc.statistic, got)
		}
	}
}

func TestLabelName(t *testing.T) {
	tests := []struct{ dimension, want string }{
		{"resourceId", "resource_id"},
		{"resourceDisplayName", "resource_display_name"},
		{"availabilityDomain", "availability_domain"},
		{"faultDomain", "fault_domain"},
		{"instancePoolId", "instance_pool_id"},
		{"backendSetName", "backend_set_name"},
		{"shape", "shape"},
		{"imageId", "image_id"},
		{"lbHTTPCode", "lb_http_code"},
		{"resource.id", "resource_id"},
		{"already_snake", "already_snake"},
		// A dimension may not take the place of a fixed label.
		{"region", "dimension_region"},
		{"Region", "dimension_region"},
		{"compartmentId", "dimension_compartment_id"},
		{"compartment_id", "dimension_compartment_id"},
		{"resourceGroup", "dimension_resource_group"},
		{"resource_group", "dimension_resource_group"},
		// Not a valid label name on its own.
		{"2xxCount", "dimension_2xx_count"},
		{"5xx", "dimension_5xx"},
		{"404", "dimension_404"},
		{"", "dimension_"},
		{"---", "dimension_"},
		// Never a reserved "__" name.
		{"__name__", "name"},
		{"_private", "private"},
	}
	fixed := map[string]bool{"region": true, "compartment_id": true, "resource_group": true}
	for _, tc := range tests {
		got := LabelName(tc.dimension)
		if got != tc.want {
			t.Errorf("LabelName(%q) = %q, want %q", tc.dimension, got, tc.want)
		}
		if !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(got) || fixed[got] {
			t.Errorf("LabelName(%q) = %q is not usable as a dimension label", tc.dimension, got)
		}
	}
}

// ---------------------------------------------------------------------------
// (3) window
// ---------------------------------------------------------------------------

func TestWindow(t *testing.T) {
	// 04:00:00 UTC is a multiple of 1m, 5m and 1h since the epoch.
	boundary := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	if boundary.Unix() != 1797480000 {
		t.Fatalf("fixture: boundary is %d", boundary.Unix())
	}
	const delay = 3 * time.Minute
	for _, iv := range []time.Duration{time.Minute, 5 * time.Minute, time.Hour} {
		tests := []struct {
			name    string
			now     time.Time // now-delay is boundary plus the offset in the name
			wantEnd time.Time
		}{
			{"one nanosecond before the boundary", boundary.Add(delay - 1), boundary.Add(-iv)},
			{"exactly on the boundary", boundary.Add(delay), boundary},
			{"one nanosecond after the boundary", boundary.Add(delay + 1), boundary},
			{"middle of the interval", boundary.Add(delay + iv/2), boundary},
			{"one nanosecond before the next boundary", boundary.Add(delay + iv - 1), boundary},
			{"exactly on the next boundary", boundary.Add(delay + iv), boundary.Add(iv)},
			{"one nanosecond after the next boundary", boundary.Add(delay + iv + 1), boundary.Add(iv)},
		}
		for _, tc := range tests {
			t.Run(iv.String()+"/"+tc.name, func(t *testing.T) {
				start, end := window(tc.now, delay, iv)
				if !end.Equal(tc.wantEnd) {
					t.Errorf("end = %s, want %s", end.Format(time.RFC3339Nano), tc.wantEnd.Format(time.RFC3339Nano))
				}
				if wantStart := tc.wantEnd.Add(-2 * iv); !start.Equal(wantStart) {
					t.Errorf("start = %s, want %s", start.Format(time.RFC3339Nano), wantStart.Format(time.RFC3339Nano))
				}
				if end.Sub(start) != 2*iv {
					t.Errorf("window is %s long, want %s", end.Sub(start), 2*iv)
				}
				if end.UnixNano()%int64(iv) != 0 {
					t.Errorf("end %s is not a multiple of %s", end.Format(time.RFC3339Nano), iv)
				}
				if end.After(tc.now.Add(-delay)) {
					t.Errorf("end %s is after now-delay", end.Format(time.RFC3339Nano))
				}
			})
		}
	}

	t.Run("without delay", func(t *testing.T) {
		start, end := window(boundary.Add(7*time.Minute+30*time.Second), 0, 5*time.Minute)
		if want := boundary.Add(5 * time.Minute); !end.Equal(want) || !start.Equal(want.Add(-10*time.Minute)) {
			t.Errorf("window = [%s, %s)", start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
		}
	})

	// The grid is the Unix epoch, not the wall clock of the given time zone.
	t.Run("time zone with a half hour offset", func(t *testing.T) {
		zone := time.FixedZone("half", 5*3600+1800)
		start, end := window(boundary.Add(delay+10*time.Minute).In(zone), delay, time.Hour)
		if !end.Equal(boundary) || !start.Equal(boundary.Add(-2*time.Hour)) {
			t.Errorf("window = [%s, %s)", start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
		}
	})

	// floor, not truncation towards zero.
	t.Run("before the epoch", func(t *testing.T) {
		start, end := window(time.Unix(0, -1), 0, time.Minute)
		if !end.Equal(time.Unix(-60, 0)) || !start.Equal(time.Unix(-180, 0)) {
			t.Errorf("window = [%s, %s)", start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
		}
	})
}

// ---------------------------------------------------------------------------
// New
// ---------------------------------------------------------------------------

func TestNewRejectsInvalidInput(t *testing.T) {
	api := &fakeAPI{}
	jobs := []model.Job{cpuJob}
	tests := []struct {
		name string
		api  model.API
		jobs []model.Job
		opts Options
	}{
		{"no api", nil, jobs, Options{Interval: 5 * time.Minute}},
		{"no jobs", api, nil, Options{Interval: 5 * time.Minute}},
		{"zero interval", api, jobs, Options{}},
		{"negative interval", api, jobs, Options{Interval: -time.Minute}},
		{"interval with seconds", api, jobs, Options{Interval: 90 * time.Second}},
		{"negative delay", api, jobs, Options{Interval: 5 * time.Minute, Delay: -time.Second}},
	}
	for _, tc := range tests {
		if c, err := New(tc.api, tc.jobs, tc.opts); err == nil || c != nil {
			t.Errorf("%s: New = (%v, %v), want an error", tc.name, c, err)
		}
	}
	if _, err := New(api, jobs, Options{Interval: 5 * time.Minute}); err != nil {
		t.Errorf("New with zero delay and defaults: %v", err)
	}
}

func TestNewRejectsAmbiguousMetricFamily(t *testing.T) {
	other := cpuJob
	other.Metric = "CPUUtilization"
	other.Region = "ap-chuncheon-1"
	if _, err := New(&fakeAPI{}, []model.Job{cpuJob, other}, testOptions()); err == nil {
		t.Fatal("direct collector accepted ambiguous sources from different regions")
	}
	other.Metric = cpuJob.Metric
	if _, err := New(&fakeAPI{}, []model.Job{cpuJob, other}, testOptions()); err != nil {
		t.Fatalf("same source in two regions: %v", err)
	}
}

func TestNewCopiesJobs(t *testing.T) {
	api := &fakeAPI{fn: func(context.Context, model.Query) ([]model.Stream, error) { return nil, nil }}
	jobs := []model.Job{cpuJob}
	c := newCollector(t, api, jobs...)
	jobs[0].Metric = "ChangedAfterNew"
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := api.recorded(); len(got) != 1 || got[0].Job != cpuJob {
		t.Errorf("queries = %+v, want the job as it was given to New", got)
	}
}

// ---------------------------------------------------------------------------
// (4) Query passed to the API
// ---------------------------------------------------------------------------

func TestRefreshQueries(t *testing.T) {
	jobs := []model.Job{
		{Region: "ap-seoul-1", CompartmentID: "ocid1.tenancy.oc1..exampleuniqueid", InSubtree: true,
			Namespace: "oci_computeagent", Metric: "CpuUtilization", Statistic: "mean"},
		{Region: "ap-chuncheon-1", CompartmentID: fakeCompartment,
			Namespace: "oci_vcn", ResourceGroup: "edge", Metric: "VnicToNetworkBytes", Statistic: "p99.9"},
	}
	// now-delay is 04:05:30.5 UTC.
	tests := []struct {
		interval   time.Duration
		mql        string
		start, end time.Time
	}{
		{time.Minute, "1m", time.Date(2026, 12, 17, 4, 3, 0, 0, time.UTC), time.Date(2026, 12, 17, 4, 5, 0, 0, time.UTC)},
		{5 * time.Minute, "5m", time.Date(2026, 12, 17, 3, 55, 0, 0, time.UTC), time.Date(2026, 12, 17, 4, 5, 0, 0, time.UTC)},
		{time.Hour, "1h", time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC), time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)},
	}
	type ctxKey struct{}
	for _, tc := range tests {
		t.Run(tc.mql, func(t *testing.T) {
			var ctxValues []any
			api := &fakeAPI{}
			api.fn = func(ctx context.Context, _ model.Query) ([]model.Stream, error) {
				ctxValues = append(ctxValues, ctx.Value(ctxKey{}))
				return nil, nil
			}
			opts := testOptions()
			opts.Interval = tc.interval
			c, err := New(api, jobs, opts)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := api.recorded(); len(got) != 0 {
				t.Fatalf("New ran %d queries", len(got))
			}
			if err := c.Refresh(context.WithValue(context.Background(), ctxKey{}, "round")); err != nil {
				t.Fatalf("Refresh: %v", err)
			}
			got := api.recorded()
			if len(got) != len(jobs) {
				t.Fatalf("%d queries, want one per job (%d)", len(got), len(jobs))
			}
			for i, q := range got {
				if q.Job != jobs[i] {
					t.Errorf("query %d: Job = %+v, want %+v", i, q.Job, jobs[i])
				}
				if q.Interval != tc.mql {
					t.Errorf("query %d: Interval = %q, want %q", i, q.Interval, tc.mql)
				}
				if !q.Start.Equal(tc.start) {
					t.Errorf("query %d: Start = %s, want %s", i, q.Start.Format(time.RFC3339Nano), tc.start.Format(time.RFC3339Nano))
				}
				if !q.End.Equal(tc.end) {
					t.Errorf("query %d: End = %s, want %s", i, q.End.Format(time.RFC3339Nano), tc.end.Format(time.RFC3339Nano))
				}
				if ctxValues[i] != "round" {
					t.Errorf("query %d: Summarize did not get the context of Refresh", i)
				}
			}
			if api.listCalls != 0 {
				t.Errorf("ListMetrics called %d times", api.listCalls)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// (5) Which datapoint is published
// ---------------------------------------------------------------------------

func TestAmbiguousSamplesFailTheWholeJob(t *testing.T) {
	start := time.Unix(1200, 0)
	end := start.Add(5 * time.Minute)
	for _, points := range [][]model.Point{
		{pt(start, 1), pt(start, 2)},
		{pt(start, 2), pt(start, 1)},
		{pt(start, math.NaN()), pt(start.Add(time.Minute), 3)},
	} {
		got, class := jobSamples(model.Job{}, []model.Stream{stream("first", pt(start, 0)), stream("second", points...)}, start, end)
		if got != nil || class == "" {
			t.Error("published a stream with conflicting or invalid points")
		}
	}
	got, class := jobSamples(model.Job{}, []model.Stream{stream("first", pt(start, 1), pt(start, 1))}, start, end)
	if len(got) != 1 || class != "" {
		t.Error("an identical repeated point should be harmless")
	}
}

func TestNewestPointInWindow(t *testing.T) {
	tests := []struct {
		name   string
		points []model.Point
		want   string // "<value> <timestamp in ms>", "" when nothing may be published
	}{
		{"newest of two points", []model.Point{pt(winStart, 1), pt(inWindow, 2)}, "2 1797480000000"},
		{"points out of order", []model.Point{pt(inWindow, 2), pt(winStart, 1)}, "2 1797480000000"},
		{"newest in the middle of the list", []model.Point{pt(winStart, 1), pt(inWindow.Add(4*time.Minute), 3), pt(inWindow, 2)}, "3 1797480240000"},
		{"point at end is ignored", []model.Point{pt(inWindow, 2), pt(winEnd, 9)}, "2 1797480000000"},
		{"point at end listed first is ignored", []model.Point{pt(winEnd, 9), pt(inWindow, 2)}, "2 1797480000000"},
		{"point after end is ignored", []model.Point{pt(inWindow, 2), pt(winEnd.Add(5*time.Minute), 9)}, "2 1797480000000"},
		{"one nanosecond before end is published", []model.Point{pt(inWindow, 2), pt(winEnd.Add(-1), 7)}, "7 1797480299999"},
		{"point at start is published", []model.Point{pt(winStart, 5)}, "5 1797479700000"},
		{"one nanosecond before start is ignored", []model.Point{pt(winStart.Add(-1), 5)}, ""},
		{"only a point at end", []model.Point{pt(winEnd, 9)}, ""},
		{"only points outside the window", []model.Point{pt(winStart.Add(-5*time.Minute), 1), pt(winEnd, 9), pt(winEnd.Add(5*time.Minute), 9)}, ""},
		{"no points", nil, ""},
		{"timestamp keeps milliseconds", []model.Point{pt(inWindow.Add(250*time.Millisecond), 4)}, "4 1797480000250"},
		{"a reported zero is published", []model.Point{pt(inWindow, 0)}, "0 1797480000000"},
		{"negative fraction", []model.Point{pt(inWindow, -0.125)}, "-0.125 1797480000000"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeAPI{fn: answers(map[string]answer{
				"CpuUtilization.mean": {streams: []model.Stream{stream("r1", tc.points...)}},
			})}
			c := newCollector(t, api, cpuJob)
			if err := c.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh: %v", err)
			}
			out := render(t, c)
			if tc.want == "" {
				// No sample at all: an empty stream is neither a zero nor a failure.
				wantOCILines(t, out)
				wantNoSubstring(t, "output", out, `resource_id="r1"`, cpuName+"{")
				wantValue(t, out, "oci_exporter_streams", "0")
			} else {
				wantOCILines(t, out, cpuName+`{region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",resource_id="r1"} `+tc.want)
				wantValue(t, out, "oci_exporter_streams", "1")
			}
			wantValue(t, out, jobErrorSeries(cpuJob), "0")
			wantValue(t, out, "oci_exporter_last_refresh_success", "1")
		})
	}
}

func TestStreamWithoutPointInWindowIsNotPublished(t *testing.T) {
	api := &fakeAPI{fn: answers(map[string]answer{
		"CpuUtilization.mean": {streams: []model.Stream{
			stream("stale", pt(winStart.Add(-10*time.Minute), 55)),
			stream("live", pt(inWindow, 42.5)),
			stream("future", pt(winEnd, 66)),
			stream("empty"),
		}},
	})}
	c := newCollector(t, api, cpuJob)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	out := render(t, c)
	wantOCILines(t, out, line(cpuName, "live", "42.5", inWindow))
	wantNoSubstring(t, "output", out, "stale", "future", "empty")
	wantValue(t, out, "oci_exporter_streams", "1")
}

// ---------------------------------------------------------------------------
// (6) Exact text
// ---------------------------------------------------------------------------

const exactText = `# HELP oci_computeagent_cpu_utilization_max OCI Monitoring metric CpuUtilization (max) of namespace oci_computeagent.
# TYPE oci_computeagent_cpu_utilization_max gauge
oci_computeagent_cpu_utilization_max{region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",resource_id="ocid1.instance.oc1..exampleinstancea"} 97.25 1797480000000
# HELP oci_computeagent_cpu_utilization_mean OCI Monitoring metric CpuUtilization (mean) of namespace oci_computeagent.
# TYPE oci_computeagent_cpu_utilization_mean gauge
oci_computeagent_cpu_utilization_mean{region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",availability_domain="AD-1",dimension_region="ap-seoul-1",fault_domain="FAULT-DOMAIN-1",resource_display_name="web-a",resource_id="ocid1.instance.oc1..exampleinstancea"} 12.5 1797480000000
oci_computeagent_cpu_utilization_mean{region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",resource_display_name="back\\slash \"quoted\"\nline2",resource_id="ocid1.instance.oc1..exampleinstanceb"} 0 1797479700000
# HELP oci_exporter_build_info Build information of the OCI Monitoring exporter.
# TYPE oci_exporter_build_info gauge
oci_exporter_build_info{version="1.2.3"} 1
# HELP oci_exporter_job_error 1 when the last refresh of this query failed or has not run yet, 0 otherwise.
# TYPE oci_exporter_job_error gauge
oci_exporter_job_error{region="ap-chuncheon-1",namespace="oci_vcn",metric="VnicToNetworkBytes",statistic="sum"} 0
oci_exporter_job_error{region="ap-seoul-1",namespace="oci_computeagent",metric="CpuUtilization",statistic="max"} 0
oci_exporter_job_error{region="ap-seoul-1",namespace="oci_computeagent",metric="CpuUtilization",statistic="mean"} 0
# HELP oci_exporter_last_refresh_success 1 when every query of the last refresh succeeded, 0 otherwise.
# TYPE oci_exporter_last_refresh_success gauge
oci_exporter_last_refresh_success 1
# HELP oci_exporter_last_refresh_timestamp_seconds Unix time of the last refresh in seconds, 0 before the first refresh.
# TYPE oci_exporter_last_refresh_timestamp_seconds gauge
oci_exporter_last_refresh_timestamp_seconds 1.7974805105e+09
# HELP oci_exporter_streams Number of OCI metric samples published by the last refresh.
# TYPE oci_exporter_streams gauge
oci_exporter_streams 4
# HELP oci_vcn_vnic_to_network_bytes_sum OCI Monitoring metric VnicToNetworkBytes (sum) of namespace oci_vcn.
# TYPE oci_vcn_vnic_to_network_bytes_sum gauge
oci_vcn_vnic_to_network_bytes_sum{region="ap-chuncheon-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",resource_group="edge",resource_id="ocid1.vnic.oc1..examplevnic"} 1536 1797480000000
`

func TestWriteMetricsExactText(t *testing.T) {
	// Jobs and streams are deliberately not in output order.
	jobs := []model.Job{
		{Region: "ap-chuncheon-1", CompartmentID: fakeCompartment, Namespace: "oci_vcn", ResourceGroup: "edge", Metric: "VnicToNetworkBytes", Statistic: "sum"},
		cpuJob,
		{Region: fakeRegion, CompartmentID: fakeCompartment, Namespace: "oci_computeagent", Metric: "CpuUtilization", Statistic: "max"},
	}
	api := &fakeAPI{fn: answers(map[string]answer{
		"VnicToNetworkBytes.sum": {streams: []model.Stream{{
			// No resource group on the stream: the job's is used.
			CompartmentID: fakeCompartment,
			Dimensions:    map[string]string{"resourceId": "ocid1.vnic.oc1..examplevnic"},
			Points:        []model.Point{pt(inWindow, 1536)},
		}}},
		"CpuUtilization.mean": {streams: []model.Stream{
			{
				CompartmentID: fakeCompartment,
				Dimensions: map[string]string{
					"resourceId":          "ocid1.instance.oc1..exampleinstanceb",
					"resourceDisplayName": "back\\slash \"quoted\"\nline2",
				},
				Points: []model.Point{pt(winStart, 0), pt(winEnd, 50)},
			},
			{
				// No compartment on the stream: the job's is used.
				Dimensions: map[string]string{
					"resourceId":          "ocid1.instance.oc1..exampleinstancea",
					"resourceDisplayName": "web-a",
					"region":              "ap-seoul-1",
					"faultDomain":         "FAULT-DOMAIN-1",
					"availabilityDomain":  "AD-1",
				},
				Points: []model.Point{pt(winStart, 11), pt(inWindow, 12.5)},
			},
		}},
		"CpuUtilization.max": {streams: []model.Stream{{
			CompartmentID: fakeCompartment,
			Dimensions:    map[string]string{"resourceId": "ocid1.instance.oc1..exampleinstancea"},
			Points:        []model.Point{pt(inWindow, 97.25)},
		}}},
	})}
	c := newCollector(t, api, jobs...)

	// Map iteration order changes between rounds; the text may not.
	for round := 1; round <= 20; round++ {
		if err := c.Refresh(context.Background()); err != nil {
			t.Fatalf("round %d: Refresh: %v", round, err)
		}
		var b bytes.Buffer
		if err := c.WriteMetrics(&b); err != nil {
			t.Fatalf("round %d: WriteMetrics: %v", round, err)
		}
		if got := b.String(); got != exactText {
			gl, wl := strings.Split(got, "\n"), strings.Split(exactText, "\n")
			for i := 0; i < len(gl) || i < len(wl); i++ {
				var g, w string
				if i < len(gl) {
					g = gl[i]
				}
				if i < len(wl) {
					w = wl[i]
				}
				if g != w {
					t.Fatalf("round %d: line %d differs\n got: %q\nwant: %q\nfull output:\n%s", round, i+1, g, w, got)
				}
			}
			t.Fatalf("round %d: output differs:\n%s", round, got)
		}
	}
	if err := checkFormat(exactText); err != nil {
		t.Errorf("the expected text itself is malformed: %v", err)
	}
}

func TestLabelValueEscapingRoundTrip(t *testing.T) {
	values := map[string]string{
		"backslash":            `C:\temp\new`,
		"quote":                `say "hi"`,
		"newline":              "first\nsecond",
		"backslashN":           `not\na newline`,
		"trailingBackslash":    `ends with \`,
		"quoteAfterBackslash":  `\"`,
		"structuralCharacters": `a="b",c={d} # x`,
		"unicode":              "서버 α",
		"empty":                "",
	}
	dims := map[string]string{}
	for k, v := range values {
		dims[k] = v
	}
	api := &fakeAPI{fn: answers(map[string]answer{
		"CpuUtilization.mean": {streams: []model.Stream{{Dimensions: dims, Points: []model.Point{pt(inWindow, 1)}}}},
	})}
	c := newCollector(t, api, cpuJob)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	out := render(t, c)
	samples, err := parseText(out)
	if err != nil {
		t.Fatal(err)
	}
	var found *parsedSample
	for i := range samples {
		if samples[i].name == cpuName {
			found = &samples[i]
		}
	}
	if found == nil {
		t.Fatalf("no %s sample in:\n%s", cpuName, out)
	}
	got := map[string]string{}
	for _, p := range found.labels {
		got[p[0]] = p[1]
	}
	for k, v := range values {
		if g, ok := got[LabelName(k)]; !ok || g != v {
			t.Errorf("label %s reads back as %q (present=%v), want %q", LabelName(k), g, ok, v)
		}
	}
	// One physical line per sample, whatever the values contain.
	if n := len(ociLines(out)); n != 1 {
		t.Errorf("%d OCI lines, want 1:\n%s", n, out)
	}
}

func TestInvalidUTF8IsReplaced(t *testing.T) {
	api := &fakeAPI{fn: answers(map[string]answer{
		"CpuUtilization.mean": {streams: []model.Stream{{
			Dimensions: map[string]string{"resourceDisplayName": "bad\xffname"},
			Points:     []model.Point{pt(inWindow, 1)},
		}}},
	})}
	c := newCollector(t, api, cpuJob)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	out := render(t, c) // render rejects invalid UTF-8
	if !strings.Contains(out, "resource_display_name=\"bad\uFFFDname\"") {
		t.Errorf("invalid byte not replaced by U+FFFD:\n%s", out)
	}
}

func TestHelpAndJobLabelsAreEscaped(t *testing.T) {
	job := cpuJob
	job.Metric = "Cpu\n\"Utilization\\"
	api := &fakeAPI{fn: func(context.Context, model.Query) ([]model.Stream, error) {
		return []model.Stream{stream("r1", pt(inWindow, 1))}, nil
	}}
	c := newCollector(t, api, job)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	out := render(t, c) // render rejects a HELP line broken by a raw newline
	wantValue(t, out, `oci_exporter_job_error{region="ap-seoul-1",namespace="oci_computeagent",metric="Cpu\n\"Utilization\\",statistic="mean"}`, "0")
	if want := "# HELP " + cpuName + ` OCI Monitoring metric Cpu\n"Utilization\\ (mean) of namespace oci_computeagent.` + "\n"; !strings.Contains(out, want) {
		t.Errorf("HELP line is not escaped as %q:\n%s", want, out)
	}
}

func TestFixedLabelsFromJobAndStream(t *testing.T) {
	const child = "ocid1.compartment.oc1..examplechild"
	rid := func() map[string]string { return map[string]string{"resourceId": "r1"} }
	tests := []struct {
		name     string
		jobGroup string
		stream   model.Stream
		want     string // label text
	}{
		{"job compartment when the stream has none", "",
			model.Stream{Dimensions: rid()},
			`region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",resource_id="r1"`},
		{"stream compartment of a subtree query", "",
			model.Stream{CompartmentID: child, Dimensions: rid()},
			`region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..examplechild",resource_id="r1"`},
		{"resource group of the job", "edge",
			model.Stream{CompartmentID: fakeCompartment, Dimensions: rid()},
			`region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",resource_group="edge",resource_id="r1"`},
		{"resource group of the stream", "",
			model.Stream{CompartmentID: fakeCompartment, ResourceGroup: "core", Dimensions: rid()},
			`region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",resource_group="core",resource_id="r1"`},
		{"no dimensions", "",
			model.Stream{CompartmentID: fakeCompartment},
			`region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid"`},
		{"dimensions named like fixed labels", "",
			model.Stream{CompartmentID: fakeCompartment, Dimensions: map[string]string{
				"resourceId": "r1", "region": "dim-region", "compartmentId": "dim-compartment", "resourceGroup": "dim-group", "2xx": "digit"}},
			`region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",dimension_2xx="digit",dimension_compartment_id="dim-compartment",dimension_region="dim-region",dimension_resource_group="dim-group",resource_id="r1"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := cpuJob
			job.ResourceGroup = tc.jobGroup
			s := tc.stream
			s.Points = []model.Point{pt(inWindow, 3)}
			api := &fakeAPI{fn: answers(map[string]answer{"CpuUtilization.mean": {streams: []model.Stream{s}}})}
			c := newCollector(t, api, job)
			if err := c.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh: %v", err)
			}
			wantOCILines(t, render(t, c), cpuName+"{"+tc.want+"} 3 1797480000000")
		})
	}
}

// ---------------------------------------------------------------------------
// (7) Failure rule
// ---------------------------------------------------------------------------

func TestFailedJobPublishesNothingAndOthersAreKept(t *testing.T) {
	api := &fakeAPI{fn: answers(map[string]answer{
		"CpuUtilization.mean":    {err: errors.New("fake upstream failure")},
		"MemoryUtilization.mean": {streams: []model.Stream{stream("m1", pt(inWindow, 30))}},
	})}
	c := newCollector(t, api, cpuJob, memJob)
	if err := c.Refresh(context.Background()); err == nil {
		t.Error("Refresh returned nil although a job failed")
	}
	out := render(t, c)
	wantOCILines(t, out, line(memName, "m1", "30", inWindow))
	wantNoSubstring(t, "output", out, cpuName+"{", cpuName+" ")
	wantValue(t, out, jobErrorSeries(cpuJob), "1")
	wantValue(t, out, jobErrorSeries(memJob), "0")
	wantValue(t, out, "oci_exporter_last_refresh_success", "0")
	wantValue(t, out, "oci_exporter_streams", "1")
	// A failed round is still a round.
	wantValue(t, out, "oci_exporter_last_refresh_timestamp_seconds", "1.7974805105e+09")
}

func TestRoundReplacesTheSnapshot(t *testing.T) {
	clock := &fakeClock{t: fixedNow}
	api := &fakeAPI{}
	opts := testOptions()
	opts.Now = clock.Now
	c, err := New(api, []model.Job{cpuJob, memJob}, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t1 := inWindow                 // inside round 1: [03:55, 04:05)
	t2 := t1.Add(5 * time.Minute)  // inside round 2: [04:00, 04:10)
	t3 := t1.Add(10 * time.Minute) // inside round 3: [04:05, 04:15)
	t4 := t1.Add(15 * time.Minute) // inside round 4: [04:10, 04:20)
	round := func(n int) time.Time { return fixedNow.Add(time.Duration(n-1) * 5 * time.Minute) }

	// Round 1: both jobs succeed.
	api.set(answers(map[string]answer{
		"CpuUtilization.mean":    {streams: []model.Stream{stream("r1", pt(t1, 10)), stream("r2", pt(t1, 20))}},
		"MemoryUtilization.mean": {streams: []model.Stream{stream("m1", pt(t1, 30))}},
	}))
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	out := render(t, c)
	wantOCILines(t, out, line(cpuName, "r1", "10", t1), line(cpuName, "r2", "20", t1), line(memName, "m1", "30", t1))
	wantValue(t, out, "oci_exporter_last_refresh_success", "1")
	wantValue(t, out, "oci_exporter_streams", "3")

	// Round 2: the CPU query fails. Its values of round 1 may not survive.
	clock.Set(round(2))
	api.set(answers(map[string]answer{
		"CpuUtilization.mean":    {err: errors.New("fake upstream failure")},
		"MemoryUtilization.mean": {streams: []model.Stream{stream("m1", pt(t1, 30), pt(t2, 31))}},
	}))
	if err := c.Refresh(context.Background()); err == nil {
		t.Error("round 2: Refresh returned nil although a job failed")
	}
	out = render(t, c)
	wantOCILines(t, out, line(memName, "m1", "31", t2))
	wantValue(t, out, jobErrorSeries(cpuJob), "1")
	wantValue(t, out, jobErrorSeries(memJob), "0")
	wantValue(t, out, "oci_exporter_last_refresh_success", "0")
	wantValue(t, out, "oci_exporter_streams", "1")

	// Round 3: CPU is back with one resource fewer; r1 is gone.
	clock.Set(round(3))
	api.set(answers(map[string]answer{
		"CpuUtilization.mean":    {streams: []model.Stream{stream("r2", pt(t3, 22))}},
		"MemoryUtilization.mean": {streams: []model.Stream{stream("m1", pt(t3, 32))}},
	}))
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("round 3: %v", err)
	}
	out = render(t, c)
	wantOCILines(t, out, line(cpuName, "r2", "22", t3), line(memName, "m1", "32", t3))
	wantValue(t, out, jobErrorSeries(cpuJob), "0")
	wantValue(t, out, jobErrorSeries(memJob), "0")
	wantValue(t, out, "oci_exporter_last_refresh_success", "1")
	wantValue(t, out, "oci_exporter_streams", "2")
	wantValue(t, out, "oci_exporter_last_refresh_timestamp_seconds", "1.7974811105e+09")

	// Round 4 ([04:10, 04:20)): the queries succeed but OCI has nothing new.
	// r2 only has a point older than the window (t2 = 04:05) and memory has no
	// stream at all; nothing of round 3 is carried over.
	clock.Set(round(4))
	api.set(answers(map[string]answer{
		"CpuUtilization.mean":    {streams: []model.Stream{stream("r2", pt(t2, 22))}},
		"MemoryUtilization.mean": {},
	}))
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("round 4: %v", err)
	}
	out = render(t, c)
	wantOCILines(t, out)
	wantValue(t, out, "oci_exporter_last_refresh_success", "1")
	wantValue(t, out, "oci_exporter_streams", "0")
	_ = t4
}

func TestNonFiniteValueFailsOnlyThatJob(t *testing.T) {
	for name, bad := range map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)} {
		t.Run(name, func(t *testing.T) {
			api := &fakeAPI{fn: answers(map[string]answer{
				// Valid streams on both sides of the bad one: no partial job.
				"CpuUtilization.mean": {streams: []model.Stream{
					stream("r1", pt(inWindow, 10)),
					stream("r2", pt(inWindow, bad)),
					stream("r3", pt(inWindow, 30)),
				}},
				"MemoryUtilization.mean": {streams: []model.Stream{stream("m1", pt(inWindow, 30))}},
			})}
			c := newCollector(t, api, cpuJob, memJob)
			if err := c.Refresh(context.Background()); err == nil {
				t.Error("Refresh returned nil although a job had a non-finite value")
			}
			out := render(t, c)
			wantOCILines(t, out, line(memName, "m1", "30", inWindow))
			wantNoSubstring(t, "output", out, "NaN", "Inf", cpuName+"{")
			wantValue(t, out, jobErrorSeries(cpuJob), "1")
			wantValue(t, out, jobErrorSeries(memJob), "0")
			wantValue(t, out, "oci_exporter_last_refresh_success", "0")
			wantValue(t, out, "oci_exporter_streams", "1")
		})
	}
}

func TestDuplicateSeriesFailOnlyThatJob(t *testing.T) {
	tests := map[string][]model.Stream{
		"two streams with the same label set": {
			stream("r0", pt(inWindow, 5)),
			stream("r1", pt(inWindow, 10)),
			stream("r1", pt(inWindow, 20)),
			stream("r2", pt(inWindow, 30)),
		},
		"two dimension keys with the same label name": {
			stream("r0", pt(inWindow, 5)),
			{CompartmentID: fakeCompartment, Dimensions: map[string]string{"resourceId": "r1", "resource_id": "r1"}, Points: []model.Point{pt(inWindow, 10)}},
		},
	}
	for name, streams := range tests {
		t.Run(name, func(t *testing.T) {
			api := &fakeAPI{fn: answers(map[string]answer{
				"CpuUtilization.mean":    {streams: streams},
				"MemoryUtilization.mean": {streams: []model.Stream{stream("m1", pt(inWindow, 30))}},
			})}
			c := newCollector(t, api, cpuJob, memJob)
			if err := c.Refresh(context.Background()); err == nil {
				t.Error("Refresh returned nil although a job had duplicate series")
			}
			out := render(t, c) // render rejects a series or a label that appears twice
			wantOCILines(t, out, line(memName, "m1", "30", inWindow))
			wantValue(t, out, jobErrorSeries(cpuJob), "1")
			wantValue(t, out, jobErrorSeries(memJob), "0")
			wantValue(t, out, "oci_exporter_last_refresh_success", "0")
			wantValue(t, out, "oci_exporter_streams", "1")
		})
	}
}

// Two jobs can reach the same resource (the tenancy root with its subtree and
// the child compartment itself). The series is published once, by the first
// job; the second job fails.
func TestSameSeriesFromTwoJobs(t *testing.T) {
	root := cpuJob
	root.CompartmentID = "ocid1.tenancy.oc1..exampleuniqueid"
	root.InSubtree = true
	direct := cpuJob
	api := &fakeAPI{fn: func(_ context.Context, q model.Query) ([]model.Stream, error) {
		v := 1.0
		if !q.InSubtree {
			v = 2.0
		}
		return []model.Stream{stream("r1", pt(inWindow, v))}, nil
	}}
	c := newCollector(t, api, root, direct)
	if err := c.Refresh(context.Background()); err == nil {
		t.Error("Refresh returned nil although two jobs produced the same series")
	}
	out := render(t, c) // render rejects a series that appears twice
	wantOCILines(t, out, line(cpuName, "r1", "1", inWindow))
	wantValue(t, out, jobErrorSeries(cpuJob), "1") // both jobs share this series
	wantValue(t, out, "oci_exporter_last_refresh_success", "0")
	wantValue(t, out, "oci_exporter_streams", "1")
}

// A job whose metric name would be one of the exporter's own families is never
// queried and is reported as failed, so no family appears twice.
func TestJobNamedLikeASelfMetric(t *testing.T) {
	clash := model.Job{Region: fakeRegion, CompartmentID: fakeCompartment, Namespace: "exporter", Metric: "Job", Statistic: "error"}
	if got := MetricName(clash.Namespace, clash.Metric, clash.Statistic); got != "oci_exporter_job_error" {
		t.Fatalf("fixture: MetricName = %q", got)
	}
	unnamed := model.Job{Region: fakeRegion, CompartmentID: fakeCompartment, Namespace: "oci_computeagent", Metric: "!!!", Statistic: "mean"}
	api := &fakeAPI{fn: func(_ context.Context, q model.Query) ([]model.Stream, error) {
		return []model.Stream{stream("r1", pt(inWindow, 1))}, nil
	}}
	c := newCollector(t, api, clash, unnamed, memJob)
	if err := c.Refresh(context.Background()); err == nil {
		t.Error("Refresh returned nil although two jobs cannot be published")
	}
	if got := api.recorded(); len(got) != 1 || got[0].Job != memJob {
		t.Errorf("queries = %+v, want only the publishable job", got)
	}
	out := render(t, c) // render rejects a family that appears twice
	wantOCILines(t, out, line(memName, "r1", "1", inWindow))
	wantValue(t, out, jobErrorSeries(clash), "1")
	wantValue(t, out, jobErrorSeries(unnamed), "1")
	wantValue(t, out, jobErrorSeries(memJob), "0")
	wantValue(t, out, "oci_exporter_last_refresh_success", "0")
}

// ---------------------------------------------------------------------------
// (8) Before the first Refresh, (9) self metrics
// ---------------------------------------------------------------------------

func TestBeforeFirstRefresh(t *testing.T) {
	api := &fakeAPI{}
	c := newCollector(t, api, cpuJob, memJob)
	out := render(t, c)
	wantOCILines(t, out)
	wantValue(t, out, jobErrorSeries(cpuJob), "1")
	wantValue(t, out, jobErrorSeries(memJob), "1")
	wantValue(t, out, "oci_exporter_last_refresh_success", "0")
	wantValue(t, out, "oci_exporter_last_refresh_timestamp_seconds", "0")
	wantValue(t, out, "oci_exporter_streams", "0")
	wantValue(t, out, `oci_exporter_build_info{version="1.2.3"}`, "1")
	if n := len(sampleLines(out)); n != 6 {
		t.Errorf("%d samples before the first refresh, want the 6 self metrics:\n%s", n, out)
	}
	if got := api.recorded(); len(got) != 0 || api.listCalls != 0 {
		t.Errorf("New or WriteMetrics called the API: %d queries, %d list calls", len(got), api.listCalls)
	}
}

func TestSelfMetricsAfterSuccess(t *testing.T) {
	api := &fakeAPI{fn: answers(map[string]answer{
		"CpuUtilization.mean": {streams: []model.Stream{
			stream("r1", pt(inWindow, 10)),
			stream("r2", pt(inWindow, 20)),
			stream("r3", pt(winEnd, 30)), // not published, so not counted
		}},
		"MemoryUtilization.mean": {streams: []model.Stream{stream("m1", pt(inWindow, 30))}},
	})}
	c := newCollector(t, api, cpuJob, memJob)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	out := render(t, c)
	wantValue(t, out, `oci_exporter_build_info{version="1.2.3"}`, "1")
	wantValue(t, out, jobErrorSeries(cpuJob), "0")
	wantValue(t, out, jobErrorSeries(memJob), "0")
	wantValue(t, out, "oci_exporter_last_refresh_success", "1")
	wantValue(t, out, "oci_exporter_streams", "3")
	if n := len(ociLines(out)); n != 3 {
		t.Errorf("%d OCI samples, want 3 (oci_exporter_streams must equal the published samples):\n%s", n, out)
	}
	ts, _ := lookup(out, "oci_exporter_last_refresh_timestamp_seconds")
	if v, err := strconv.ParseFloat(ts, 64); err != nil || v != 1797480510.5 {
		t.Errorf("oci_exporter_last_refresh_timestamp_seconds = %q, want the injected clock 1797480510.5", ts)
	}
	// Self metrics carry no timestamp, OCI samples always do.
	samples, err := parseText(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range samples {
		if self := strings.HasPrefix(s.name, "oci_exporter_"); self == (s.ts != "") {
			t.Errorf("%s{%s}: timestamp %q", s.name, s.raw, s.ts)
		}
	}
}

func TestOptionDefaults(t *testing.T) {
	api := &fakeAPI{fn: func(context.Context, model.Query) ([]model.Stream, error) { return nil, nil }}
	c, err := New(api, []model.Job{cpuJob}, Options{Interval: time.Minute})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	before := time.Now()
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	after := time.Now()
	out := render(t, c)
	wantValue(t, out, `oci_exporter_build_info{version="dev"}`, "1")
	ts, _ := lookup(out, "oci_exporter_last_refresh_timestamp_seconds")
	v, err := strconv.ParseFloat(ts, 64)
	if err != nil || v < float64(before.UnixMilli())/1000 || v > float64(after.UnixMilli())/1000 {
		t.Errorf("oci_exporter_last_refresh_timestamp_seconds = %q, want the wall clock between %d and %d ms", ts, before.UnixMilli(), after.UnixMilli())
	}
	// The window follows the same clock.
	q := api.recorded()[0]
	if q.End.After(after) || q.End.Before(before.Add(-time.Minute)) || q.End.Sub(q.Start) != 2*time.Minute {
		t.Errorf("window [%s, %s) does not follow the wall clock", q.Start.Format(time.RFC3339Nano), q.End.Format(time.RFC3339Nano))
	}
}

// ---------------------------------------------------------------------------
// (10) Nothing of a failed job leaks
// ---------------------------------------------------------------------------

func TestFailedJobLeaksNoOCIDAndNoUpstreamText(t *testing.T) {
	const (
		failedCompartment = "ocid1.compartment.oc1..examplefailedjob"
		childCompartment  = "ocid1.compartment.oc1..examplechildoffailedjob"
		failedInstance    = "ocid1.instance.oc1..examplefailedinstance"
		keptCompartment   = "ocid1.compartment.oc1..examplekeptjob"
		keptInstance      = "ocid1.instance.oc1..examplekeptinstance"
		upstreamText      = "NotAuthorizedOrNotFound upstream response body"
	)
	failedStream := func(v float64) model.Stream {
		return model.Stream{
			CompartmentID: childCompartment,
			Dimensions:    map[string]string{"resourceId": failedInstance},
			Points:        []model.Point{pt(inWindow, v)},
		}
	}
	upstream := fmt.Errorf("POST summarizeMetricsData?compartmentId=%s: 404 %s", failedCompartment, upstreamText)
	tests := []struct {
		name string
		a    answer
	}{
		{"request error", answer{err: upstream}},
		{"non-finite value", answer{streams: []model.Stream{failedStream(1), failedStream(math.NaN())}}},
		{"duplicate streams", answer{streams: []model.Stream{failedStream(1), failedStream(2)}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failed, kept := cpuJob, memJob
			failed.CompartmentID, kept.CompartmentID = failedCompartment, keptCompartment
			api := &fakeAPI{fn: answers(map[string]answer{
				"CpuUtilization.mean": tc.a,
				"MemoryUtilization.mean": {streams: []model.Stream{{
					CompartmentID: keptCompartment,
					Dimensions:    map[string]string{"resourceId": keptInstance},
					Points:        []model.Point{pt(inWindow, 30)},
				}}},
			})}
			c := newCollector(t, api, failed, kept)
			err := c.Refresh(context.Background())
			if err == nil {
				t.Fatal("Refresh returned nil although a job failed")
			}
			for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
				wantNoSubstring(t, "Refresh error", text,
					"ocid1.", "example", upstreamText, "NotAuthorized", "summarizeMetricsData", "404", "upstream",
					fakeRegion, "oci_computeagent", "CpuUtilization")
			}
			if errors.Is(err, upstream) || errors.Unwrap(err) != nil {
				t.Errorf("Refresh error wraps another error: %#v", err)
			}

			out := render(t, c)
			wantNoSubstring(t, "output", out, failedCompartment, childCompartment, failedInstance, "examplefailed", "examplechild", upstreamText, "NotAuthorized", "404")
			// The only OCIDs are the two labels of the job that succeeded.
			wantOCILines(t, out, memName+`{region="ap-seoul-1",compartment_id="`+keptCompartment+`",resource_id="`+keptInstance+`"} 30 1797480000000`)
			if n := strings.Count(out, "ocid1."); n != 2 {
				t.Errorf("output holds %d OCIDs, want 2 (compartment_id and resource_id of the kept job):\n%s", n, out)
			}
			wantValue(t, out, jobErrorSeries(failed), "1")
			wantValue(t, out, jobErrorSeries(kept), "0")
		})
	}
}

// ---------------------------------------------------------------------------
// (11) Context
// ---------------------------------------------------------------------------

func TestRefreshWithEndedContext(t *testing.T) {
	diskJob := model.Job{Region: fakeRegion, CompartmentID: fakeCompartment, Namespace: "oci_computeagent", Metric: "DiskBytesRead", Statistic: "sum"}
	const diskName = "oci_computeagent_disk_bytes_read_sum"
	ok := func(context.Context, model.Query) ([]model.Stream, error) {
		return []model.Stream{stream("r1", pt(inWindow, 1))}, nil
	}

	t.Run("cancelled before the round", func(t *testing.T) {
		api := &fakeAPI{fn: ok}
		c := newCollector(t, api, cpuJob, memJob, diskJob)
		if err := c.Refresh(context.Background()); err != nil {
			t.Fatalf("first round: %v", err)
		}
		if n := len(ociLines(render(t, c))); n != 3 {
			t.Fatalf("first round published %d samples, want 3", n)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := c.Refresh(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Refresh = %v, want an error wrapping context.Canceled", err)
		}
		if got := api.recorded(); len(got) != 3 {
			t.Errorf("%d queries in total, want 3: a cancelled round may not call the API", len(got))
		}
		out := render(t, c)
		wantOCILines(t, out) // the samples of the first round are gone
		for _, j := range []model.Job{cpuJob, memJob, diskJob} {
			wantValue(t, out, jobErrorSeries(j), "1")
		}
		wantValue(t, out, "oci_exporter_last_refresh_success", "0")
		wantValue(t, out, "oci_exporter_streams", "0")
	})

	t.Run("cancelled during a query", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		api := &fakeAPI{}
		api.fn = func(ctx context.Context, q model.Query) ([]model.Stream, error) {
			switch q.Metric {
			case cpuJob.Metric:
				return ok(ctx, q)
			case memJob.Metric:
				cancel()
				return nil, fmt.Errorf("fake upstream detail for %s: %w", q.CompartmentID, ctx.Err())
			}
			return ok(ctx, q)
		}
		c := newCollector(t, api, cpuJob, memJob, diskJob)
		err := c.Refresh(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Refresh = %v, want an error wrapping context.Canceled", err)
		}
		wantNoSubstring(t, "Refresh error", err.Error(), "ocid1.", "fake upstream detail")
		if got := api.recorded(); len(got) != 2 {
			t.Errorf("%d queries, want 2: no query after the cancellation", len(got))
		}
		out := render(t, c)
		wantOCILines(t, out, line(cpuName, "r1", "1", inWindow)) // finished before the cancellation
		wantValue(t, out, jobErrorSeries(cpuJob), "0")
		wantValue(t, out, jobErrorSeries(memJob), "1")
		wantValue(t, out, jobErrorSeries(diskJob), "1")
		wantValue(t, out, "oci_exporter_last_refresh_success", "0")
		wantValue(t, out, "oci_exporter_streams", "1")
	})

	t.Run("cancelled between two queries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		api := &fakeAPI{}
		api.fn = func(ctx context.Context, q model.Query) ([]model.Stream, error) {
			if q.Metric == cpuJob.Metric {
				defer cancel() // the answer arrives, then the context ends
			}
			return ok(ctx, q)
		}
		c := newCollector(t, api, cpuJob, memJob, diskJob)
		err := c.Refresh(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Refresh = %v, want an error wrapping context.Canceled", err)
		}
		if got := api.recorded(); len(got) != 1 {
			t.Errorf("%d queries, want 1: no query after the cancellation", len(got))
		}
		out := render(t, c)
		wantOCILines(t, out, line(cpuName, "r1", "1", inWindow))
		wantNoSubstring(t, "output", out, memName+"{", diskName+"{")
		wantValue(t, out, jobErrorSeries(cpuJob), "0")
		wantValue(t, out, jobErrorSeries(memJob), "1")
		wantValue(t, out, jobErrorSeries(diskJob), "1")
		wantValue(t, out, "oci_exporter_last_refresh_success", "0")
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
		defer cancel()
		api := &fakeAPI{fn: ok}
		c := newCollector(t, api, cpuJob, memJob)
		err := c.Refresh(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Refresh = %v, want an error wrapping context.DeadlineExceeded", err)
		}
		if got := api.recorded(); len(got) != 0 {
			t.Errorf("%d queries after the deadline, want 0", len(got))
		}
		out := render(t, c)
		wantOCILines(t, out)
		wantValue(t, out, jobErrorSeries(cpuJob), "1")
		wantValue(t, out, jobErrorSeries(memJob), "1")
		wantValue(t, out, "oci_exporter_last_refresh_success", "0")
	})

	// An error of the API alone is not a context error.
	t.Run("upstream error with a live context", func(t *testing.T) {
		api := &fakeAPI{fn: func(context.Context, model.Query) ([]model.Stream, error) {
			return nil, fmt.Errorf("request timed out: %w", context.DeadlineExceeded)
		}}
		c := newCollector(t, api, cpuJob, memJob)
		err := c.Refresh(context.Background())
		if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Errorf("Refresh = %v, want an error that wraps no context error", err)
		}
		if got := api.recorded(); len(got) != 2 {
			t.Errorf("%d queries, want 2: the next job still runs", len(got))
		}
	})
}

// ---------------------------------------------------------------------------
// (12) ServeHTTP
// ---------------------------------------------------------------------------

func TestServeHTTP(t *testing.T) {
	api := &fakeAPI{fn: answers(map[string]answer{
		"CpuUtilization.mean": {streams: []model.Stream{stream("r1", pt(inWindow, 42.5))}},
	})}
	c := newCollector(t, api, cpuJob)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	want := render(t, c)
	if !strings.Contains(want, line(cpuName, "r1", "42.5", inWindow)+"\n") {
		t.Fatalf("fixture: sample missing in:\n%s", want)
	}
	serve := func(method string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c.ServeHTTP(rec, httptest.NewRequest(method, "/metrics", nil))
		return rec
	}
	wantType := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		header := rec.Header().Get("Content-Type")
		mediaType, params, err := mime.ParseMediaType(header)
		if err != nil || mediaType != "text/plain" || params["version"] != "0.0.4" {
			t.Errorf("Content-Type = %q, want text/plain; version=0.0.4", header)
		}
		if !strings.HasPrefix(header, "text/plain; version=0.0.4") {
			t.Errorf("Content-Type = %q, want it to start with text/plain; version=0.0.4", header)
		}
	}

	t.Run("GET", func(t *testing.T) {
		rec := serve(http.MethodGet)
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", rec.Code)
		}
		wantType(t, rec)
		if got := rec.Body.String(); got != want {
			t.Errorf("body differs from WriteMetrics:\n%s", got)
		}
	})

	t.Run("HEAD", func(t *testing.T) {
		rec := serve(http.MethodHead)
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", rec.Code)
		}
		wantType(t, rec)
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD wrote a body of %d bytes", rec.Body.Len())
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(want)) {
			t.Errorf("Content-Length = %q, want %d (the size GET would send)", got, len(want))
		}
	})

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			rec := serve(method)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("status = %d, want 405", rec.Code)
			}
			if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") || !strings.Contains(allow, "HEAD") {
				t.Errorf("Allow = %q, want GET and HEAD", allow)
			}
			wantNoSubstring(t, "405 body", rec.Body.String(), "oci_", "ocid1.")
		})
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestWriteMetricsReturnsTheWriterError(t *testing.T) {
	c := newCollector(t, &fakeAPI{}, cpuJob)
	want := errors.New("fake writer failure")
	if err := c.WriteMetrics(failingWriter{want}); !errors.Is(err, want) {
		t.Errorf("WriteMetrics = %v, want the writer's error", err)
	}
}

// ---------------------------------------------------------------------------
// (13) Concurrency (meaningful with -race)
// ---------------------------------------------------------------------------

func TestConcurrentRefreshAndWriteMetrics(t *testing.T) {
	var cpuCalls atomic.Int64
	api := &fakeAPI{fn: func(_ context.Context, q model.Query) ([]model.Stream, error) {
		if q.Metric == memJob.Metric {
			return []model.Stream{stream("m1", pt(inWindow, 3))}, nil
		}
		if cpuCalls.Add(1)%2 == 0 {
			return nil, errors.New("fake upstream failure")
		}
		return []model.Stream{stream("r1", pt(inWindow, 1)), stream("r2", pt(inWindow, 2))}, nil
	}}
	c := newCollector(t, api, cpuJob, memJob)

	// Every output must be one whole round, never a mix of two.
	consistent := func(text string) error {
		if err := checkFormat(text); err != nil {
			return err
		}
		cpu, mem := 0, 0
		for _, l := range ociLines(text) {
			switch {
			case strings.HasPrefix(l, cpuName+"{"):
				cpu++
			case strings.HasPrefix(l, memName+"{"):
				mem++
			}
		}
		streams, _ := lookup(text, "oci_exporter_streams")
		success, _ := lookup(text, "oci_exporter_last_refresh_success")
		cpuErr, _ := lookup(text, jobErrorSeries(cpuJob))
		memErr, _ := lookup(text, jobErrorSeries(memJob))
		state := fmt.Sprintf("cpu=%d mem=%d streams=%s success=%s cpu_error=%s mem_error=%s", cpu, mem, streams, success, cpuErr, memErr)
		switch state {
		case "cpu=0 mem=0 streams=0 success=0 cpu_error=1 mem_error=1", // before the first round
			"cpu=2 mem=1 streams=3 success=1 cpu_error=0 mem_error=0", // the CPU query succeeded
			"cpu=0 mem=1 streams=1 success=0 cpu_error=1 mem_error=0": // the CPU query failed
			return nil
		}
		return fmt.Errorf("not a whole round: %s", state)
	}
	if err := consistent(render(t, c)); err != nil {
		t.Fatalf("before the first round: %v", err)
	}

	const refreshers, readers, rounds = 4, 6, 100
	var wg sync.WaitGroup
	for range refreshers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				_ = c.Refresh(context.Background()) // every other CPU query fails by design
			}
		}()
	}
	for r := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				var text string
				if r%2 == 0 {
					var b bytes.Buffer
					if err := c.WriteMetrics(&b); err != nil {
						t.Errorf("WriteMetrics: %v", err)
						return
					}
					text = b.String()
				} else {
					rec := httptest.NewRecorder()
					c.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
					text = rec.Body.String()
				}
				if err := consistent(text); err != nil {
					t.Errorf("reader %d: %v\n%s", r, err, text)
					return
				}
			}
		}()
	}
	wg.Wait()

	if got, want := len(api.recorded()), refreshers*rounds*2; got != want {
		t.Errorf("%d queries, want %d", got, want)
	}
	// After the storm one more round gives a normal snapshot.
	_ = c.Refresh(context.Background())
	if err := consistent(render(t, c)); err != nil {
		t.Errorf("after the concurrent rounds: %v", err)
	}
}
