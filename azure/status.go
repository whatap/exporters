package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/RobustPerception/azure_metrics_exporter/config"

	"github.com/prometheus/client_golang/prometheus"
)

// metricRecord is the result of one configured metric on one resource.
type metricRecord struct {
	ResourceGroup   string `json:"resource_group"`
	ResourceType    string `json:"resource_type"`
	ResourceName    string `json:"resource_name"`
	SubResourceName string `json:"sub_resource_name,omitempty"`
	MetricNamespace string `json:"metric_namespace,omitempty"`
	Metric          string `json:"metric"`
	Aggregations    string `json:"aggregations"`
	Status          string `json:"status"`
	Reason          string `json:"reason,omitempty"`
	Message         string `json:"message,omitempty"`

	labels map[string]string // resource labels as on the exported values
}

// collectionReport compares what is configured with what one collection got.
type collectionReport struct {
	CollectedAt time.Time      `json:"collected_at"`
	Seconds     float64        `json:"duration_seconds"`
	Error       string         `json:"error,omitempty"`
	Total       int            `json:"total"`
	Counts      map[string]int `json:"counts"`
	// Configuration entries that matched no resource at all.
	Empty   []string       `json:"entries_without_resources,omitempty"`
	Metrics []metricRecord `json:"metrics"`
}

func newCollectionReport() *collectionReport {
	return &collectionReport{CollectedAt: time.Now(), Counts: map[string]int{}}
}

func (r *collectionReport) record(rm resourceMeta, metric string, outcome metricOutcome) {
	labels := CreateResourceLabels(metricsPath(rm.resourceID))
	r.Metrics = append(r.Metrics, metricRecord{
		ResourceGroup:   labels["resource_group"],
		ResourceType:    labels["resource_type"],
		ResourceName:    labels["resource_name"],
		SubResourceName: labels["sub_resource_name"],
		MetricNamespace: rm.metricNamespace,
		Metric:          metric,
		Aggregations:    strings.Join(rm.aggregations, ","),
		Status:          outcome.status,
		Reason:          outcome.reason,
		Message:         hideIdentifiers(outcome.message),
		labels:          CreateResourceLabels((&url.URL{Path: metricsPath(rm.resourceID)}).String()),
	})
	r.Total++
	r.Counts[outcome.status]++
}

func (r *collectionReport) fail(err error) {
	r.Error = hideIdentifiers(diagnosticText(err.Error()))
}

// hideIdentifiers removes from Azure's messages what /config does not show
// either: the status can be read on the web.
func hideIdentifiers(text string) string {
	for _, id := range []string{sc.C.Credentials.SubscriptionID, sc.C.Credentials.TenantID, sc.C.Credentials.ClientID} {
		if id != "" {
			text = strings.ReplaceAll(text, id, "(hidden)")
		}
	}
	return text
}

// finish orders the records: what needs attention first.
func (r *collectionReport) finish() {
	r.Seconds = time.Since(r.CollectedAt).Seconds()
	rank := map[string]int{statusError: 0, statusUnsupported: 1, statusNoData: 2, statusOK: 3}
	sort.SliceStable(r.Metrics, func(i, j int) bool {
		a, b := r.Metrics[i], r.Metrics[j]
		if a.Status != b.Status {
			return rank[a.Status] < rank[b.Status]
		}
		x := []string{a.ResourceGroup, a.ResourceType, a.ResourceName, a.SubResourceName, a.Metric}
		y := []string{b.ResourceGroup, b.ResourceType, b.ResourceName, b.SubResourceName, b.Metric}
		for k := range x {
			if x[k] != y[k] {
				return x[k] < y[k]
			}
		}
		return false
	})
}

// export publishes the report as metrics. The summary has four series per
// resource type. The detail adds one series per metric that is not ok, which
// can be many, so it has to be turned on.
func (r *collectionReport) export(ch chan<- prometheus.Metric, mode string) {
	if mode == config.CollectionStatusNone {
		return
	}
	byType := map[string]map[string]int{}
	for _, m := range r.Metrics {
		if byType[m.ResourceType] == nil {
			byType[m.ResourceType] = map[string]int{}
		}
		byType[m.ResourceType][m.Status]++
	}
	for resourceType, counts := range byType {
		for _, status := range metricStatuses {
			ch <- prometheus.MustNewConstMetric(
				prometheus.NewDesc("azure_exporter_configured_metrics", "Configured metrics per resource type and collection status", nil,
					map[string]string{"resource_type": resourceType, "status": status}),
				prometheus.GaugeValue, float64(counts[status]))
		}
	}
	if mode != config.CollectionStatusDetail {
		return
	}
	published := map[string]bool{}
	for _, m := range r.Metrics {
		if m.Status == statusOK {
			continue
		}
		labels := map[string]string{"metric": m.Metric, "aggregations": m.Aggregations, "status": m.Status, "reason": m.Reason}
		for k, v := range m.labels {
			labels[k] = v
		}
		// The same metric may be configured twice. A repeated series would
		// make the whole scrape fail.
		key := seriesKey("", labels)
		if published[key] {
			continue
		}
		published[key] = true
		ch <- prometheus.MustNewConstMetric(
			prometheus.NewDesc("azure_exporter_metric_not_collected", "Configured metric without a value in the last collection", nil, labels),
			prometheus.GaugeValue, 1)
	}
}

func (r *collectionReport) writeText(w io.Writer) {
	fmt.Fprintf(w, "azure_metrics_exporter %s\n", version)
	fmt.Fprintf(w, "last collection: %s (%.1fs)\n", r.CollectedAt.Format(time.RFC3339), r.Seconds)
	if r.Error != "" {
		fmt.Fprintf(w, "collection failed: %s\n", r.Error)
	}
	fmt.Fprintf(w, "configured metrics: %d", r.Total)
	for _, status := range metricStatuses {
		fmt.Fprintf(w, ", %s %d", status, r.Counts[status])
	}
	fmt.Fprintln(w)
	for _, e := range r.Empty {
		fmt.Fprintf(w, "no resources found: %s\n", e)
	}
	if r.Total == r.Counts[statusOK] {
		return
	}
	fmt.Fprintln(w)
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "STATUS\tRESOURCE GROUP\tRESOURCE TYPE\tRESOURCE\tMETRIC\tAGGREGATIONS\tREASON\tMESSAGE")
	for _, m := range r.Metrics {
		if m.Status == statusOK {
			continue
		}
		name := m.ResourceName
		if m.SubResourceName != "" {
			name += "/" + m.SubResourceName
		}
		fmt.Fprintln(table, strings.Join([]string{m.Status, m.ResourceGroup, m.ResourceType, name, m.Metric, m.Aggregations, m.Reason, m.Message}, "\t"))
	}
	table.Flush()
}

// statusHolder keeps the report of the last collection for /status.
type statusHolder struct {
	mu     sync.Mutex
	report *collectionReport
	logged string
	empty  map[string]bool
}

var lastStatus = &statusHolder{}

func (s *statusHolder) set(r *collectionReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.report = r
	if r.Error != "" {
		return
	}
	// Metrics without data come and go, so only a change in what Azure rejects
	// is worth a line in the log.
	if problems := fmt.Sprintf("%d/%d", r.Counts[statusUnsupported], r.Counts[statusError]); problems != s.logged {
		s.logged = problems
		log.Printf("Collection status: configured=%d ok=%d no_data=%d unsupported=%d error=%d (details at /status)",
			r.Total, r.Counts[statusOK], r.Counts[statusNoData], r.Counts[statusUnsupported], r.Counts[statusError])
	}
	empty := map[string]bool{}
	for _, e := range r.Empty {
		empty[e] = true
		if !s.empty[e] {
			log.Printf("No resources found for %s", diagnosticText(e))
		}
	}
	s.empty = empty
}

func (s *statusHolder) get() *collectionReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.report
}

func statusHandler(w http.ResponseWriter, r *http.Request) {
	report := lastStatus.get()
	if report == nil {
		http.Error(w, "No collection yet. Request /metrics first.", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Query().Get("format") == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			log.Printf("Failed to write status: %v", err)
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	report.writeText(w)
}

// configHandler shows the configuration in use. Credentials are never shown,
// only whether they are set.
func configHandler(w http.ResponseWriter, r *http.Request) {
	out, err := sc.C.Redacted()
	if err != nil {
		http.Error(w, "Failed to render configuration", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(out)
}
