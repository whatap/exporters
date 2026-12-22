package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RobustPerception/azure_metrics_exporter/config"
)

// Status of one configured metric on one resource in the last collection.
const (
	statusOK          = "ok"
	statusNoData      = "no_data"
	statusUnsupported = "unsupported"
	statusError       = "error"
)

var metricStatuses = []string{statusOK, statusNoData, statusUnsupported, statusError}

// Reasons this exporter assigns itself. For rejected requests the reason is the
// Azure error code.
const (
	reasonNoValue                = "no_value"
	reasonAggregationUnsupported = "aggregation_not_supported"
	reasonNotDefined             = "not_in_metric_definitions"
	reasonBatchFailed            = "batch_request_failed"
)

var (
	// A definition lists what a resource supports. It is only looked up for
	// resources that had a metric without a value or a rejected request.
	definitionTTL      = 6 * time.Hour
	definitionErrorTTL = 10 * time.Minute
	// A metric Azure rejected is left out of the requests for this long, then
	// asked for again: the resource may have been upgraded in the meantime.
	rejectionTTL = time.Hour
)

// Time grains of Azure Monitor. A request without an interval uses PT1M.
var timeGrains = map[string]time.Duration{
	"PT1M":  time.Minute,
	"PT5M":  5 * time.Minute,
	"PT15M": 15 * time.Minute,
	"PT30M": 30 * time.Minute,
	"PT1H":  time.Hour,
	"PT6H":  6 * time.Hour,
	"PT12H": 12 * time.Hour,
	"P1D":   24 * time.Hour,
}

// Number of grains to look back for a metric that has no one-minute values.
// The newest intervals can still be empty, so the last one with a value is used.
const coarseGrainLookback = 6

type metricDefinition struct {
	aggregations []string
	grain        string // empty when one-minute values exist or it is unknown
}

type definitionEntry struct {
	expires time.Time
	metrics map[string]metricDefinition // by lower-case metric name, nil when the lookup failed
}

type metricOutcome struct {
	status  string
	reason  string
	message string
}

type rejection struct {
	metricOutcome
	expires time.Time
}

// metricSupport remembers per resource what Azure supports, so that one
// unsupported metric does not cost the other metrics of the same request.
type metricSupport struct {
	mu          sync.Mutex
	now         func() time.Time
	definitions map[string]definitionEntry
	rejections  map[string]rejection
}

func newMetricSupport() *metricSupport {
	return &metricSupport{
		now:         time.Now,
		definitions: map[string]definitionEntry{},
		rejections:  map[string]rejection{},
	}
}

func definitionKey(resourceID, namespace string) string {
	return strings.ToLower(resourceID + "|" + namespace)
}

func rejectionKey(rm resourceMeta, metric string) string {
	return definitionKey(rm.resourceID, rm.metricNamespace) + "|" + strings.ToLower(metric) + "|" +
		strings.Join(rm.aggregations, ",") + "|" + strings.Join(rm.dimensions, ",") + "|" + strconv.Itoa(rm.top)
}

// lookup returns the known definition of a metric. known is false until the
// definitions of the resource were read successfully.
func (s *metricSupport) lookup(rm resourceMeta, metric string) (def metricDefinition, defined, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.definitions[definitionKey(rm.resourceID, rm.metricNamespace)]
	if entry.metrics == nil {
		return metricDefinition{}, false, false
	}
	def, defined = entry.metrics[strings.ToLower(metric)]
	return def, defined, true
}

// due returns the resources whose definitions were never read or are old, each
// of them once.
func (s *metricSupport) due(resources []resourceMeta) []resourceMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []resourceMeta
	seen := map[string]bool{}
	for _, rm := range resources {
		key := definitionKey(rm.resourceID, rm.metricNamespace)
		entry, ok := s.definitions[key]
		if !seen[key] && (!ok || !s.now().Before(entry.expires)) {
			due = append(due, rm)
		}
		seen[key] = true
	}
	return due
}

func (s *metricSupport) storeDefinitions(rm resourceMeta, metrics map[string]metricDefinition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := definitionKey(rm.resourceID, rm.metricNamespace)
	if metrics == nil {
		// Keep what was read before, it is still the best information.
		s.definitions[key] = definitionEntry{expires: s.now().Add(definitionErrorTTL), metrics: s.definitions[key].metrics}
		return
	}
	s.definitions[key] = definitionEntry{expires: s.now().Add(definitionTTL), metrics: metrics}
}

// remember leaves a rejected metric out of the next requests. Without the
// definitions of the resource the verdict is less certain and kept shorter.
func (s *metricSupport) remember(r metricResult, definitionsKnown bool) {
	if !r.rejected {
		return
	}
	ttl := rejectionTTL
	if !definitionsKnown {
		ttl = definitionErrorTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejections[rejectionKey(r.rm, r.metric)] = rejection{metricOutcome: r.outcome, expires: s.now().Add(ttl)}
}

func (s *metricSupport) rejected(rm resourceMeta, metric string) (metricOutcome, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := rejectionKey(rm, metric)
	r, ok := s.rejections[key]
	if !ok {
		return metricOutcome{}, false
	}
	if !s.now().Before(r.expires) {
		delete(s.rejections, key)
		return metricOutcome{}, false
	}
	return r.metricOutcome, true
}

// planRequests turns the metrics configured for one resource into requests.
// Metrics Azure rejected recently are reported instead of requested. A metric
// that is missing from the known definitions is asked for on its own, and a
// metric without one-minute values is asked for with its smallest time grain.
func (ac *AzureClient) planRequests(base resourceMeta, metrics []config.Metric, resourceAggregations []string, report *collectionReport) []resourceMeta {
	var requested []config.Metric
	grains := map[string]string{}
	alone := map[string]bool{}
	for _, m := range metrics {
		probe := base
		probe.aggregations = effectiveAggregations(m, resourceAggregations)
		probe.dimensions = m.Dimensions
		probe.top = m.Top
		if outcome, ok := ac.support.rejected(probe, m.Name); ok {
			report.record(probe, m.Name, outcome)
			continue
		}
		if def, defined, known := ac.support.lookup(base, m.Name); known {
			alone[m.Name] = !defined
			grains[m.Name] = def.grain
		}
		requested = append(requested, m)
	}

	var requests []resourceMeta
	for _, group := range groupMetrics(requested, resourceAggregations, grains, alone) {
		requests = append(requests, base.withMetrics(group))
	}
	return requests
}

// withMetrics returns the request for one group of metrics of the resource.
func (rm resourceMeta) withMetrics(group metricGroup) resourceMeta {
	rm.metricNames = group.metricNames
	rm.metrics = strings.Join(group.metricNames, ",")
	rm.aggregations = group.aggregations
	rm.dimensions = group.dimensions
	rm.top = group.top
	rm.grain = group.grain
	rm.resourceURL = metricRequestURL(rm.resourceID, rm.metricNamespace, rm.metrics, rm.aggregations, rm.dimensions, rm.top, rm.grain)
	return rm
}

// single returns the request for one metric of the group.
func (rm resourceMeta) single(metric, grain string) resourceMeta {
	return rm.withMetrics(metricGroup{
		metricNames:  []string{metric},
		aggregations: rm.aggregations,
		dimensions:   rm.dimensions,
		top:          rm.top,
		grain:        grain,
	})
}

func (rm resourceMeta) singles() []resourceMeta {
	requests := make([]resourceMeta, 0, len(rm.metricNames))
	for _, metric := range rm.metricNames {
		requests = append(requests, rm.single(metric, rm.grain))
	}
	return requests
}

// splitRequest turns a rejected request into requests Azure can accept, as far
// as the definitions of the resource tell, or else into one per metric.
func (ac *AzureClient) splitRequest(rm resourceMeta, report *collectionReport) []resourceMeta {
	metrics := make([]config.Metric, 0, len(rm.metricNames))
	for _, name := range rm.metricNames {
		metrics = append(metrics, config.Metric{Name: name, Aggregations: rm.aggregations, Dimensions: rm.dimensions, Top: rm.top})
	}
	requests := ac.planRequests(rm, metrics, nil, report)
	if len(requests) == 1 && requests[0].metrics == rm.metrics && requests[0].grain == rm.grain {
		return rm.singles()
	}
	return requests
}

// loadDefinitions reads the metric definitions of the resources in batches.
// A failed lookup is not an error of the collection: the metrics concerned keep
// the status Azure gave them and the lookup is repeated later.
func (ac *AzureClient) loadDefinitions(resources []resourceMeta) {
	for i := 0; i < len(resources); i += batchSize {
		j := i + batchSize
		if j > len(resources) {
			j = len(resources)
		}
		urls := make([]string, 0, j-i)
		for _, rm := range resources[i:j] {
			urls = append(urls, definitionsURL(rm.resourceID, rm.metricNamespace))
		}

		body, err := ac.getBatchResponseBody(urls)
		var batch AzureBatchMetricResponse
		if err == nil && body != nil {
			err = json.Unmarshal(body, &batch)
		}
		if err != nil {
			log.Printf("Failed to read metric definitions: %s", diagnosticText(err.Error()))
		}
		for k, rm := range resources[i:j] {
			if err != nil || k >= len(batch.Responses) {
				ac.support.storeDefinitions(rm, nil)
				continue
			}
			ac.support.storeDefinitions(rm, parseDefinitions(rm, batch.Responses[k].HttpStatusCode, batch.Responses[k].Content))
		}
	}
}

func parseDefinitions(rm resourceMeta, httpStatusCode int, content json.RawMessage) map[string]metricDefinition {
	if httpStatusCode != http.StatusOK {
		code, message := azureErrorDetail(content)
		log.Printf("Received %d status for metric definitions of resource %s code=%s message=%s",
			httpStatusCode, diagnosticText(rm.resourceID), diagnosticText(code), diagnosticText(message))
		return nil
	}
	var response AzureMetricDefinitionResponse
	if err := json.Unmarshal(content, &response); err != nil || len(response.MetricDefinitionResponses) == 0 {
		log.Printf("No metric definitions for resource %s", diagnosticText(rm.resourceID))
		return nil
	}
	metrics := make(map[string]metricDefinition, len(response.MetricDefinitionResponses))
	for _, d := range response.MetricDefinitionResponses {
		grains := make([]string, 0, len(d.MetricAvailabilities))
		for _, a := range d.MetricAvailabilities {
			grains = append(grains, a.TimeGrain)
		}
		metrics[strings.ToLower(d.Name.Value)] = metricDefinition{
			aggregations: d.SupportedAggregationTypes,
			grain:        coarseGrain(grains),
		}
	}
	return metrics
}

// coarseGrain returns the smallest time grain of a metric that has no
// one-minute values, and an empty string for every other metric.
func coarseGrain(grains []string) string {
	smallest := ""
	for _, g := range grains {
		g = strings.ToUpper(g)
		d, ok := timeGrains[g]
		if !ok {
			continue
		}
		if d == time.Minute {
			return ""
		}
		if smallest == "" || d < timeGrains[smallest] {
			smallest = g
		}
	}
	return smallest
}

func supportsAnyAggregation(def metricDefinition, aggregations []string) bool {
	if len(def.aggregations) == 0 {
		return true // not stated
	}
	for _, want := range aggregations {
		for _, have := range def.aggregations {
			if strings.EqualFold(want, have) {
				return true
			}
		}
	}
	return false
}

func definitionsURL(resource, metricNamespace string) string {
	values := url.Values{}
	values.Add("api-version", "2018-01-01")
	if metricNamespace != "" {
		values.Add("metricnamespace", metricNamespace)
	}
	u := url.URL{
		Path:     fmt.Sprintf("/subscriptions/%s%s/providers/microsoft.insights/metricDefinitions", sc.C.Credentials.SubscriptionID, resource),
		RawQuery: values.Encode(),
	}
	return u.String()
}
