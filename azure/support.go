package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"net/url"
	"sort"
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

// Reasons this exporter assigns itself. For refused requests the reason is the
// Azure error code.
const (
	reasonNoValue                = "no_value"
	reasonAggregationUnsupported = "aggregation_not_supported"
	reasonNotDefined             = "not_in_metric_definitions"
	reasonBatchFailed            = "batch_request_failed"
	reasonUnreadable             = "unreadable_response"
)

var (
	// A definition lists what a resource supports. It is only looked up for
	// resources that had a metric without a value or a refused request.
	definitionTTL      = 6 * time.Hour
	definitionErrorTTL = 10 * time.Minute

	// How long a metric that was never collected is left out of the requests
	// after Azure refused it once, twice and so on in a row. Azure also refuses
	// metrics it supports now and then, so only a metric that is missing from
	// the definitions of its resource is left out after the first refusal.
	pauses          = []time.Duration{0, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, time.Hour}
	pausesUndefined = []time.Duration{10 * time.Minute, time.Hour}
)

// A metric that was collected before is only left out after Azure refused it
// for this long without a break.
const patience = time.Hour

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

type metricOutcome struct {
	status  string
	reason  string
	message string
}

// verdict is how Azure answered the requests for one metric so far.
type verdict struct {
	works    bool          // Azure accepted it before
	refusals int           // in a row
	since    time.Time     // first of these refusals
	outcome  metricOutcome // of the last refusal
	until    time.Time     // the metric is left out until then
}

// resourceSupport is what is known about one resource and metric namespace.
type resourceSupport struct {
	used        time.Time                   // last collection that asked for it
	definitions map[string]metricDefinition // by lower-case metric name, nil while unknown
	expires     time.Time                   // when to read the definitions again
	verdicts    map[string]verdict
	turn        int // number of the last turn in which its refused requests were followed up
}

// undefined tells whether the metric is missing from the known definitions.
func (e *resourceSupport) undefined(metric string) bool {
	_, defined := e.definitions[strings.ToLower(metric)]
	return e.definitions != nil && !defined
}

// metricSupport remembers per resource what Azure supports, so that one
// unsupported metric does not cost the other metrics of the same request.
type metricSupport struct {
	mu        sync.Mutex
	now       func() time.Time
	resources map[string]*resourceSupport
	turns     int
}

func newMetricSupport() *metricSupport {
	return &metricSupport{now: time.Now, resources: map[string]*resourceSupport{}}
}

func supportKey(rm resourceMeta) string {
	return strings.ToLower(rm.resourceID + "|" + rm.metricNamespace)
}

// verdictKey tells apart the forms in which a metric can be asked for: Azure
// may refuse one of them only.
func verdictKey(rm resourceMeta, metric string) string {
	return strings.ToLower(metric) + "|" + strings.Join(rm.aggregations, ",") + "|" +
		strings.Join(rm.dimensions, ",") + "|" + strconv.Itoa(rm.top)
}

// spread extends d by up to its own length, always by the same share for one
// key. What was learned in one collection is then not checked again in one.
func spread(d time.Duration, key string) time.Duration {
	h := fnv.New32a()
	h.Write([]byte(key))
	return d + d*time.Duration(h.Sum32()%1000)/1000
}

// entry returns what is known about the resource of rm, the caller holds mu.
func (s *metricSupport) entry(rm resourceMeta) *resourceSupport {
	key := supportKey(rm)
	if s.resources[key] == nil {
		s.resources[key] = &resourceSupport{used: s.now(), verdicts: map[string]verdict{}}
	}
	return s.resources[key]
}

// lookup returns the known definition of a metric. known is false until the
// definitions of the resource were read successfully.
func (s *metricSupport) lookup(rm resourceMeta, metric string) (def metricDefinition, defined, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.resources[supportKey(rm)]
	if e == nil || e.definitions == nil {
		return metricDefinition{}, false, false
	}
	def, defined = e.definitions[strings.ToLower(metric)]
	return def, defined, true
}

// due tells whether the definitions of a resource were never read or are old.
func (s *metricSupport) due(rm resourceMeta) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.resources[supportKey(rm)]
	return e == nil || !s.now().Before(e.expires)
}

// storeDefinitions keeps the definitions of a resource. nil means that they
// could not be read: what was read before is still the best information.
func (s *metricSupport) storeDefinitions(rm resourceMeta, metrics map[string]metricDefinition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ttl := s.entry(rm), definitionErrorTTL
	if metrics != nil {
		e.definitions, ttl = metrics, definitionTTL
	}
	e.expires = s.now().Add(spread(ttl, supportKey(rm)))
}

// answered remembers whether Azure accepted the request for a metric.
func (s *metricSupport) answered(r metricResult) {
	if r.outcome.status == statusError && !r.refused {
		return // throttled or failed, which tells nothing about the metric
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, key := s.entry(r.rm), verdictKey(r.rm, r.metric)
	if !r.refused {
		e.verdicts[key] = verdict{works: true}
		return
	}
	v := e.verdicts[key]
	if v.refusals == 0 {
		v.since = s.now()
	}
	v.refusals++
	v.outcome, v.until = r.outcome, s.now()
	if !v.works || s.now().Sub(v.since) >= patience {
		steps := pauses
		if e.undefined(r.metric) {
			steps = pausesUndefined
		}
		v.until = v.until.Add(spread(steps[min(v.refusals, len(steps))-1], supportKey(r.rm)+key))
	}
	e.verdicts[key] = v
}

// plan tells how to ask for a metric. One that is left out for now is returned
// with its last outcome. When Azure just refused a request with the metric in it,
// a metric without a definition is kept apart even if it worked before.
func (s *metricSupport) plan(rm resourceMeta, metric string, justRefused bool) (p plannedMetric, leftOut *metricOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.resources[supportKey(rm)]
	if e == nil {
		return p, nil
	}
	e.used = s.now()
	v := e.verdicts[verdictKey(rm, metric)]
	if v.refusals > 0 && s.now().Before(v.until) {
		return p, &v.outcome
	}
	p.grain = e.definitions[strings.ToLower(metric)].grain
	p.suspect = v.refusals > 0 || (justRefused || !v.works) && e.undefined(metric)
	return p, nil
}

// sortByTurn puts refused requests in the order in which they are followed up.
// Azure never accepts some groups as a whole. They have to be split every time
// and must not keep the others waiting, so the resource whose turn was longest
// ago comes first. Suspects come last, the others are more likely to hold
// metrics that work.
func (s *metricSupport) sortByTurn(refused []refusedRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sort.SliceStable(refused, func(i, j int) bool {
		a, b := s.entry(refused[i].rm).turn, s.entry(refused[j].rm).turn
		return a < b || a == b && !refused[i].rm.suspect && refused[j].rm.suspect
	})
}

// tookTurn ends the turn of the resources asked. One that was refused again
// keeps its place, its requests still have to be asked metric by metric.
func (s *metricSupport) tookTurn(asked []resourceMeta, refused []refusedRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	open := map[string]bool{}
	for _, r := range refused {
		open[supportKey(r.rm)] = true
	}
	for _, rm := range asked {
		if !open[supportKey(rm)] {
			s.turns++
			s.entry(rm).turn = s.turns
		}
	}
}

// sortByExpiry puts the resources first whose definitions were never read or
// are the oldest. Those that cannot be read must not use up the limit for ever.
func (s *metricSupport) sortByExpiry(resources []resourceMeta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sort.SliceStable(resources, func(i, j int) bool {
		return s.entry(resources[i]).expires.Before(s.entry(resources[j]).expires)
	})
}

// forget drops resources that are no longer collected.
func (s *metricSupport) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, e := range s.resources {
		if s.now().Sub(e.used) > definitionTTL {
			delete(s.resources, key)
		}
	}
}

// planRequests turns the metrics configured for one resource into requests.
// Metrics Azure refused recently are reported instead of requested.
//
// Metrics only share a request when they would without anything left out or kept
// apart. If they moved up instead, a metric Azure always accepted could end up in
// a request it refuses.
func (ac *AzureClient) planRequests(base resourceMeta, metrics []config.Metric, resourceAggregations []string, justRefused bool, report *collectionReport) []resourceMeta {
	var planned []plannedMetric
	position := map[string]int{}
	for _, m := range metrics {
		probe := base
		probe.aggregations = effectiveAggregations(m, resourceAggregations)
		probe.dimensions = m.Dimensions
		probe.top = m.Top
		form := verdictKey(probe, "")
		chunk := position[form] / batchSize
		position[form]++
		p, leftOut := ac.support.plan(probe, m.Name, justRefused)
		if leftOut != nil {
			report.record(probe, m.Name, *leftOut)
			continue
		}
		p.Metric, p.chunk = m, chunk
		planned = append(planned, p)
	}

	var requests []resourceMeta
	for _, group := range groupMetrics(planned, resourceAggregations) {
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
	rm.suspect = group.suspect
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

// singles repeats a refused request with one metric at a time.
func (ac *AzureClient) singles(rm resourceMeta) []resourceMeta {
	requests := make([]resourceMeta, 0, len(rm.metricNames))
	for _, metric := range rm.metricNames {
		requests = append(requests, rm.single(metric, rm.grain))
	}
	return requests
}

// splitRequest turns a refused request into requests Azure can accept, as far
// as the definitions of the resource tell, or else into one per metric.
func (ac *AzureClient) splitRequest(rm resourceMeta, report *collectionReport) []resourceMeta {
	metrics := make([]config.Metric, 0, len(rm.metricNames))
	for _, name := range rm.metricNames {
		metrics = append(metrics, config.Metric{Name: name, Aggregations: rm.aggregations, Dimensions: rm.dimensions, Top: rm.top})
	}
	requests := ac.planRequests(rm, metrics, nil, true, report)
	if len(requests) == 1 && requests[0].metrics == rm.metrics && requests[0].grain == rm.grain {
		return ac.singles(rm)
	}
	return requests
}

// loadDefinitions reads the metric definitions of the resources in batches, as
// far as they are due and up to the limit. A failed lookup is not an error of
// the collection: the metrics concerned keep the status Azure gave them and the
// lookup is repeated later.
func (ac *AzureClient) loadDefinitions(wanted []resourceMeta) {
	var resources []resourceMeta
	seen := map[string]bool{}
	for _, rm := range wanted {
		if key := supportKey(rm); !seen[key] && len(resources) < followUpLimit && ac.support.due(rm) {
			seen[key] = true
			resources = append(resources, rm)
		}
	}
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
	// An empty list is an answer too: some types of resources have no metrics.
	if err := json.Unmarshal(content, &response); err != nil || response.MetricDefinitionResponses == nil {
		log.Printf("No metric definitions in the response for resource %s", diagnosticText(rm.resourceID))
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
