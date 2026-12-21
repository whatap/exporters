// Package collector runs the configured OCI Monitoring queries once per round
// and renders the newest datapoint of every stream in the Prometheus text
// exposition format. It uses the standard library only.
package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/whatap/oci_metrics_exporter/model"
)

const contentType = "text/plain; version=0.0.4; charset=utf-8"

// Names of the exporter's own metric families. A job may not map to one of them.
const (
	nameBuildInfo   = "oci_exporter_build_info"
	nameJobError    = "oci_exporter_job_error"
	nameLastSuccess = "oci_exporter_last_refresh_success"
	nameLastTime    = "oci_exporter_last_refresh_timestamp_seconds"
	nameStreams     = "oci_exporter_streams"
)

// Failure classes. They are the only detail of a failed job that leaves the
// collector, so an error can never carry an OCID or upstream response text.
const (
	classRequest   = "request failed"
	classInvalid   = "invalid data"
	classDuplicate = "duplicate series"
	classCancelled = "cancelled"
	classTimeout   = "timed out"
)

// maxListedJobs bounds the number of failed jobs named in a Refresh error.
const maxListedJobs = 5

// Options configures a Collector.
type Options struct {
	Interval time.Duration    // poll period and MQL interval, a whole number of minutes
	Delay    time.Duration    // how far behind the clock the window ends
	Now      func() time.Time // defaults to time.Now
	Version  string           // defaults to "dev"
}

// Collector queries OCI Monitoring and keeps the last round as a snapshot.
type Collector struct {
	api       model.API
	jobs      []model.Job
	names     []string // metric family name per job, "" when the job cannot be published
	jobLabels []string // rendered oci_exporter_job_error labels per job
	interval  time.Duration
	delay     time.Duration
	mql       string
	now       func() time.Time
	version   string

	refreshMu sync.Mutex // one round at a time, so an older round never replaces a newer one
	mu        sync.RWMutex
	snap      *snapshot // immutable once stored
}

type sample struct {
	labels string // rendered label pairs without braces
	value  float64
	ms     int64 // OCI datapoint time in milliseconds
	timed  bool  // false for the exporter's own metrics
}

type family struct {
	name    string
	help    string
	samples []sample
}

type snapshot struct {
	families []*family // sorted by name, samples sorted by labels
}

// New returns a Collector for jobs. Before the first Refresh it reports every
// job as failed and publishes no OCI sample.
func New(api model.API, jobs []model.Job, o Options) (*Collector, error) {
	if api == nil {
		return nil, errors.New("collector: api is required")
	}
	if len(jobs) == 0 {
		return nil, errors.New("collector: at least one job is required")
	}
	if o.Interval <= 0 {
		return nil, errors.New("collector: interval must be positive")
	}
	if o.Delay < 0 {
		return nil, errors.New("collector: delay must not be negative")
	}
	mql, err := mqlInterval(o.Interval)
	if err != nil {
		return nil, err
	}
	c := &Collector{
		api:      api,
		jobs:     append([]model.Job(nil), jobs...),
		interval: o.Interval,
		delay:    o.Delay,
		mql:      mql,
		now:      o.Now,
		version:  o.Version,
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.version == "" {
		c.version = "dev"
	}
	c.names = make([]string, len(c.jobs))
	c.jobLabels = make([]string, len(c.jobs))
	failed := make([]bool, len(c.jobs))
	families := make(model.Families)
	for i, j := range c.jobs {
		name, ok := families.Register(j)
		if !ok {
			return nil, fmt.Errorf("collector: metric name collision at job %d", i)
		}
		if isSelfName(name) {
			name = ""
		}
		c.names[i] = name
		c.jobLabels[i] = renderPairs([][2]string{
			{"region", j.Region},
			{"namespace", j.Namespace},
			{"metric", j.Metric},
			{"statistic", j.Statistic},
		})
		failed[i] = true
	}
	c.snap = c.buildSnapshot(nil, failed, false, time.Time{}, 0)
	return c, nil
}

// mqlInterval renders d as an MQL interval: whole hours as "<n>h", otherwise
// whole minutes as "<n>m".
func mqlInterval(d time.Duration) (string, error) {
	switch {
	case d <= 0 || d%time.Minute != 0:
		return "", errors.New("collector: interval must be a whole number of minutes")
	case d%time.Hour == 0:
		return strconv.FormatInt(int64(d/time.Hour), 10) + "h", nil
	default:
		return strconv.FormatInt(int64(d/time.Minute), 10) + "m", nil
	}
}

// window returns the query window of a round: end is now-delay rounded down
// to a multiple of interval since the Unix epoch, start is two intervals earlier.
func window(now time.Time, delay, interval time.Duration) (start, end time.Time) {
	n := now.Add(-delay).UnixNano()
	iv := int64(interval)
	q := n / iv
	if n%iv < 0 {
		q--
	}
	end = time.Unix(0, q*iv).UTC()
	start = end.Add(-2 * interval)
	return start, end
}

// Refresh runs every job once and replaces the snapshot with the result. It
// returns nil when every job succeeded.
func (c *Collector) Refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	now := c.now()
	start, end := window(now, c.delay, c.interval)

	classes := make([]string, len(c.jobs)) // "" means the job succeeded
	fams := make(map[string]*family)
	seen := make(map[string]struct{}) // family name and label set of every accepted sample
	streams := 0
	var ctxErr error

	for i, job := range c.jobs {
		if err := ctx.Err(); err != nil {
			ctxErr = err
			for j := i; j < len(c.jobs); j++ {
				classes[j] = ctxClass(err)
			}
			break
		}
		name := c.names[i]
		if name == "" {
			classes[i] = classInvalid
			continue
		}
		res, err := c.api.Summarize(ctx, model.Query{Job: job, Interval: c.mql, Start: start, End: end})
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				ctxErr = cerr
				classes[i] = ctxClass(cerr)
			} else {
				classes[i] = classRequest
			}
			continue
		}
		samples, class := jobSamples(job, res, start, end)
		if class == "" {
			for _, s := range samples {
				if _, dup := seen[name+"{"+s.labels]; dup {
					class = classDuplicate // an earlier job already owns this series
					break
				}
			}
		}
		if class != "" {
			classes[i] = class
			continue
		}
		if len(samples) == 0 {
			continue
		}
		f := fams[name]
		if f == nil {
			f = &family{name: name, help: jobHelp(job)}
			fams[name] = f
		}
		for _, s := range samples {
			seen[name+"{"+s.labels] = struct{}{}
		}
		f.samples = append(f.samples, samples...)
		streams += len(samples)
	}

	failed := make([]bool, len(classes))
	for i, cl := range classes {
		failed[i] = cl != ""
	}
	snap := c.buildSnapshot(fams, failed, true, now, streams)
	c.mu.Lock()
	c.snap = snap
	c.mu.Unlock()

	return refreshError(classes, ctxErr)
}

func ctxClass(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return classTimeout
	}
	return classCancelled
}

// refreshError states how many jobs failed and, for the first few, the job
// position (1-based, in configuration order) and failure class.
func refreshError(classes []string, ctxErr error) error {
	failed := 0
	var parts []string
	for i, cl := range classes {
		if cl == "" {
			continue
		}
		failed++
		if len(parts) < maxListedJobs {
			parts = append(parts, "job "+strconv.Itoa(i+1)+": "+cl)
		}
	}
	if failed == 0 {
		return nil
	}
	msg := fmt.Sprintf("collector: %d of %d jobs failed (%s", failed, len(classes), strings.Join(parts, "; "))
	if failed > len(parts) {
		msg += fmt.Sprintf("; and %d more", failed-len(parts))
	}
	msg += ")"
	if ctxErr != nil {
		return fmt.Errorf("%s: %w", msg, ctxErr)
	}
	return errors.New(msg)
}

// jobSamples turns the streams of one job into samples. A non-empty class
// means the whole job failed.
func jobSamples(job model.Job, streams []model.Stream, start, end time.Time) ([]sample, string) {
	out := make([]sample, 0, len(streams))
	seen := make(map[string]struct{}, len(streams))
	for _, s := range streams {
		labels, ok := streamLabels(job, s)
		if !ok {
			return nil, classInvalid
		}
		if _, dup := seen[labels]; dup {
			return nil, classDuplicate
		}
		seen[labels] = struct{}{}
		// OCI returns one value per timestamp and stream. A conflicting
		// repeat must not depend on the order the points arrived in.
		byTime := make(map[time.Time]float64, len(s.Points))
		for _, p := range s.Points {
			if p.Time.Before(start) || !p.Time.Before(end) {
				continue
			}
			if math.IsNaN(p.Value) || math.IsInf(p.Value, 0) {
				return nil, classInvalid
			}
			at := p.Time.UTC()
			if value, exists := byTime[at]; exists && value != p.Value {
				return nil, classDuplicate
			}
			byTime[at] = p.Value
		}
		p, ok := newestPoint(s.Points, start, end)
		if !ok {
			continue // nothing in the window: publish nothing, never a zero
		}
		out = append(out, sample{labels: labels, value: p.Value, ms: p.Time.UnixMilli(), timed: true})
	}
	return out, ""
}

// newestPoint returns the newest point with start <= time < end. It does not
// rely on the order of points.
func newestPoint(points []model.Point, start, end time.Time) (model.Point, bool) {
	var best model.Point
	found := false
	for _, p := range points {
		if p.Time.Before(start) || !p.Time.Before(end) {
			continue
		}
		if !found || p.Time.After(best.Time) {
			best, found = p, true
		}
	}
	return best, found
}

// streamLabels renders the label set of one stream: fixed labels first, then
// the dimensions sorted by converted name. ok is false when two dimensions
// convert to the same label name.
func streamLabels(job model.Job, s model.Stream) (string, bool) {
	compartment := s.CompartmentID
	if compartment == "" {
		compartment = job.CompartmentID
	}
	group := s.ResourceGroup
	if group == "" {
		group = job.ResourceGroup
	}
	pairs := make([][2]string, 0, 3+len(s.Dimensions))
	pairs = append(pairs, [2]string{"region", job.Region}, [2]string{"compartment_id", compartment})
	if group != "" {
		pairs = append(pairs, [2]string{"resource_group", group})
	}
	fixed := len(pairs)
	names := make(map[string]struct{}, len(s.Dimensions))
	for k, v := range s.Dimensions {
		n := LabelName(k)
		if _, dup := names[n]; dup {
			return "", false
		}
		names[n] = struct{}{}
		pairs = append(pairs, [2]string{n, v})
	}
	dims := pairs[fixed:]
	sort.Slice(dims, func(a, b int) bool { return dims[a][0] < dims[b][0] })
	return renderPairs(pairs), true
}

func renderPairs(pairs [][2]string) string {
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(p[0])
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(p[1]))
		b.WriteByte('"')
	}
	return b.String()
}

var (
	labelValueEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	helpEscaper       = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

func escapeLabelValue(v string) string {
	return labelValueEscaper.Replace(strings.ToValidUTF8(v, "\uFFFD"))
}

func jobHelp(j model.Job) string {
	return "OCI Monitoring metric " + j.Metric + " (" + j.Statistic + ") of namespace " + j.Namespace + "."
}

// buildSnapshot adds the exporter's own families to fams and sorts everything.
func (c *Collector) buildSnapshot(fams map[string]*family, failed []bool, refreshed bool, at time.Time, streams int) *snapshot {
	all := make([]*family, 0, len(fams)+5)
	for _, f := range fams {
		all = append(all, f)
	}

	// Jobs that differ only in compartment or resource group share one
	// job_error series; it is 1 when any of them failed.
	jobErr := make(map[string]float64, len(c.jobs))
	success := refreshed
	for i, l := range c.jobLabels {
		if failed[i] {
			jobErr[l] = 1
			success = false
		} else if _, ok := jobErr[l]; !ok {
			jobErr[l] = 0
		}
	}
	je := &family{name: nameJobError, help: "1 when the last refresh of this query failed or has not run yet, 0 otherwise."}
	for l, v := range jobErr {
		je.samples = append(je.samples, sample{labels: l, value: v})
	}

	var last, ok float64
	if refreshed {
		last = float64(at.UnixMilli()) / 1000
	}
	if success {
		ok = 1
	}
	all = append(all,
		&family{name: nameBuildInfo, help: "Build information of the OCI Monitoring exporter.",
			samples: []sample{{labels: renderPairs([][2]string{{"version", c.version}}), value: 1}}},
		je,
		&family{name: nameLastSuccess, help: "1 when every query of the last refresh succeeded, 0 otherwise.",
			samples: []sample{{value: ok}}},
		&family{name: nameLastTime, help: "Unix time of the last refresh in seconds, 0 before the first refresh.",
			samples: []sample{{value: last}}},
		&family{name: nameStreams, help: "Number of OCI metric samples published by the last refresh.",
			samples: []sample{{value: float64(streams)}}},
	)

	sort.Slice(all, func(a, b int) bool { return all[a].name < all[b].name })
	for _, f := range all {
		s := f.samples
		sort.Slice(s, func(a, b int) bool { return s[a].labels < s[b].labels })
	}
	return &snapshot{families: all}
}

func isSelfName(name string) bool {
	switch name {
	case nameBuildInfo, nameJobError, nameLastSuccess, nameLastTime, nameStreams:
		return true
	}
	return false
}

func (c *Collector) render() []byte {
	c.mu.RLock()
	snap := c.snap
	c.mu.RUnlock()

	var b bytes.Buffer
	for _, f := range snap.families {
		b.WriteString("# HELP ")
		b.WriteString(f.name)
		b.WriteByte(' ')
		b.WriteString(helpEscaper.Replace(strings.ToValidUTF8(f.help, "\uFFFD")))
		b.WriteString("\n# TYPE ")
		b.WriteString(f.name)
		b.WriteString(" gauge\n")
		for _, s := range f.samples {
			b.WriteString(f.name)
			if s.labels != "" {
				b.WriteByte('{')
				b.WriteString(s.labels)
				b.WriteByte('}')
			}
			b.WriteByte(' ')
			b.WriteString(strconv.FormatFloat(s.value, 'g', -1, 64))
			if s.timed {
				b.WriteByte(' ')
				b.WriteString(strconv.FormatInt(s.ms, 10))
			}
			b.WriteByte('\n')
		}
	}
	return b.Bytes()
}

// WriteMetrics writes the current snapshot in the Prometheus text format.
func (c *Collector) WriteMetrics(w io.Writer) error {
	_, err := w.Write(c.render())
	return err
}

// ServeHTTP answers GET and HEAD with the current snapshot and every other
// method with 405.
func (c *Collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body := c.render()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// MetricName returns the same Prometheus name used during config validation.
func MetricName(namespace, metric, statistic string) string {
	return model.MetricName(namespace, metric, statistic)
}

// LabelName normalizes a dimension key without shadowing fixed labels.
func LabelName(dimension string) string {
	return model.LabelName(dimension)
}
