package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/RobustPerception/azure_metrics_exporter/config"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	kingpin "gopkg.in/alecthomas/kingpin.v2"
)

var (
	// Build-time variables injected via -ldflags
	version     = "dev"
	releaseDate = "unknown"

	sc = &config.SafeConfig{
		C: &config.Config{},
	}
	ac                    = NewAzureClient()
	configFile            = kingpin.Flag("config.file", "Azure exporter configuration file.").Default("azure.yml").String()
	listenAddress         = kingpin.Flag("web.listen-address", "The address to listen on for HTTP requests.").Default(":9276").String()
	listMetricDefinitions = kingpin.Flag("list.definitions", "List available metric definitions for the given resources and exit.").Bool()
	listMetricNamespaces  = kingpin.Flag("list.namespaces", "List available metric namespaces for the given resources and exit.").Bool()
	showVersion           = kingpin.Flag("version", "Print version and exit.").Bool()
	invalidMetricChars    = regexp.MustCompile("[^a-zA-Z0-9_:]")
	azureErrorDesc        = prometheus.NewDesc("azure_error", "Error collecting metrics", nil, nil)
	batchSize             = 20

	// Finding out why metrics have no value takes extra requests: definitions,
	// a refused request once more in parts, then metric by metric, and larger
	// time grains. About this many of each kind are sent, the rest waits for the
	// next collections, so that a large configuration still answers in time.
	followUpLimit = 200
)

// Collector generic collector type
type Collector struct{}

// Describe implemented with dummy data to satisfy interface.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- prometheus.NewDesc("dummy", "dummy", nil, nil)
}

type resourceMeta struct {
	resourceID      string
	resourceURL     string
	metricNamespace string
	metrics         string
	metricNames     []string
	aggregations    []string
	dimensions      []string
	top             int
	grain           string
	suspect         bool // see metricGroup
	resource        AzureResource
}

// metricResult is the outcome of one metric of a request. refused is set when
// Azure answered 400 to a request for this metric alone.
type metricResult struct {
	rm      resourceMeta
	metric  string
	outcome metricOutcome
	refused bool
}

// withoutValue is true when Azure answered, but not with a value.
func (r metricResult) withoutValue() bool {
	return r.refused || r.outcome.status == statusNoData
}

func (rm resourceMeta) results(outcome metricOutcome, refused bool) []metricResult {
	results := make([]metricResult, 0, len(rm.metricNames))
	for _, metric := range rm.metricNames {
		results = append(results, metricResult{rm: rm, metric: metric, outcome: outcome, refused: refused})
	}
	return results
}

// published keeps what one collection already exported.
type published struct {
	resources map[string]bool
	series    map[string]bool
	zeros     map[string]zeroSeries // by series key
}

// zeroSeries is a series Azure returned a time stamp but no value for.
type zeroSeries struct {
	rm     resourceMeta
	metric string
	name   string
	labels map[string]string
}

func newPublished() *published {
	return &published{resources: map[string]bool{}, series: map[string]bool{}, zeros: map[string]zeroSeries{}}
}

// export publishes a series unless this collection already did: a repeated
// series would make the whole scrape fail.
func (p *published) export(ch chan<- prometheus.Metric, name string, labels map[string]string, v float64) bool {
	key := seriesKey(name, labels)
	if p.series[key] {
		return false
	}
	p.series[key] = true
	ch <- prometheus.MustNewConstMetric(prometheus.NewDesc(name, name, nil, labels), prometheus.GaugeValue, v)
	return true
}

// azureErrorDetail reads the error code and message. Azure uses both the
// top-level and the nested form.
func azureErrorDetail(content json.RawMessage) (code, message string) {
	type apiError struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	var detail struct {
		apiError
		Error apiError `json:"error"`
	}
	_ = json.Unmarshal(content, &detail)
	if detail.Code == "" {
		detail.Code = detail.Error.Code
	}
	if detail.Message == "" {
		detail.Message = detail.Error.Message
	}
	if detail.Code == "" && detail.Message == "" {
		detail.Message = string(content)
	}
	return detail.Code, detail.Message
}

// refusedRequest is a request for several metrics that Azure refused. results
// is what is known unless the metrics are asked for separately.
type refusedRequest struct {
	rm      resourceMeta
	results []metricResult
}

// extractMetrics exports the values of one metrics response and returns the
// outcome of every requested metric. split is true when Azure refused a request
// for several metrics, which does not tell which of them is the problem.
func (c *Collector) extractMetrics(ch chan<- prometheus.Metric, rm resourceMeta, httpStatusCode int, content json.RawMessage, done *published) (results []metricResult, split bool) {
	if httpStatusCode != http.StatusOK {
		code, message := azureErrorDetail(content)
		log.Printf("Received %d status for resource %s metrics=%s aggregations=%s code=%s message=%s URL=%s", httpStatusCode, diagnosticText(rm.resourceID), diagnosticText(rm.metrics), diagnosticText(strings.Join(rm.aggregations, ",")), diagnosticText(code), diagnosticText(message), diagnosticText(rm.resourceURL))
		if code == "" {
			code = fmt.Sprintf("http_%d", httpStatusCode)
		}
		outcome := metricOutcome{status: statusError, reason: diagnosticText(code), message: diagnosticText(message)}
		refused := httpStatusCode == http.StatusBadRequest
		split = refused && len(rm.metricNames) > 1
		return rm.results(outcome, refused && !split), split
	}
	var metricValueData AzureMetricValueResponse
	if err := json.Unmarshal(content, &metricValueData); err != nil {
		// One unreadable answer does not cost the metrics of the other requests.
		log.Printf("Unreadable response for resource %s metrics=%s: %s", diagnosticText(rm.resourceID), diagnosticText(rm.metrics), diagnosticText(err.Error()))
		return rm.results(metricOutcome{status: statusError, reason: reasonUnreadable, message: diagnosticText(err.Error())}, false), false
	}

	if len(metricValueData.Value) == 0 {
		log.Printf("Metric %v not found at target %v\n", rm.metrics, rm.resourceURL)
		return rm.results(metricOutcome{status: statusNoData, reason: reasonNoValue}, false), false
	}

	exported := false
	withValue := map[string]bool{}
	for _, value := range metricValueData.Value {
		// Ensure Azure metric names conform to Prometheus metric name conventions
		metricName := strings.Replace(value.Name.Value, " ", "_", -1)
		metricName = strings.ToLower(metricName + "_" + value.Unit)
		metricName = strings.Replace(metricName, "/", "_per_", -1)
		if rm.metricNamespace != "" {
			metricName = strings.ToLower(rm.metricNamespace + "_" + metricName)
		}
		metricName = invalidMetricChars.ReplaceAllString(metricName, "_")

		// A metric split by dimensions has one time series per dimension value.
		// A metric with no data in the window is skipped on its own so that the
		// other metrics of the same request are still exported.
		if len(value.Timeseries) == 0 {
			log.Printf("No metric data returned for metric %v at target %v\n", value.Name.Value, rm.resourceURL)
			continue
		}
		for _, series := range value.Timeseries {
			point, hasValue := latestPoint(series.Data, rm.aggregations, rm.grain != "")
			if point == nil {
				continue
			}
			if hasValue {
				withValue[strings.ToLower(value.Name.Value)] = true
			}
			labels := CreateResourceLabels(rm.resourceURL)
			for _, dimension := range series.Metadatavalues {
				if dimension.Name.Value != "" {
					labels[dimensionLabel(dimension.Name.Value)] = dimension.Value
				}
			}

			for _, aggregation := range aggregationSuffixes {
				if !hasAggregation(rm.aggregations, aggregation.name) {
					continue
				}
				name := metricName + aggregation.suffix
				if v := point.value(aggregation.name); v != nil {
					if done.export(ch, name, labels, *v) {
						exported = true
					} else {
						log.Printf("Skipping repeated series %s %v at target %v\n", name, labels, rm.resourceURL)
					}
				} else if key := seriesKey(name, labels); rm.grain == "" && !done.series[key] {
					if _, repeated := done.zeros[key]; !repeated {
						done.zeros[key] = zeroSeries{rm: rm, metric: value.Name.Value, name: name, labels: labels}
						exported = true
					}
				}
			}
		}
	}

	for _, metric := range rm.metricNames {
		outcome := metricOutcome{status: statusNoData, reason: reasonNoValue}
		if withValue[strings.ToLower(metric)] {
			outcome = metricOutcome{status: statusOK}
		}
		results = append(results, metricResult{rm: rm, metric: metric, outcome: outcome})
	}

	if !exported {
		return results, false
	}
	if _, ok := done.resources[rm.resource.ID]; !ok {
		infoLabels := CreateAllResourceLabelsFrom(rm)
		ch <- prometheus.MustNewConstMetric(
			prometheus.NewDesc("azure_resource_info", "Azure information available for resource", nil, infoLabels),
			prometheus.GaugeValue,
			1,
		)
		done.resources[rm.resource.ID] = true
	}
	return results, false
}

// collectBatches sends the metric requests in batches. It returns the outcome
// of every metric and the requests for several metrics that Azure refused.
func (c *Collector) collectBatches(ch chan<- prometheus.Metric, resources []resourceMeta, done *published) (results []metricResult, refused []refusedRequest, err error) {
	for i := 0; i < len(resources); i += batchSize {
		j := i + batchSize

		// don't forget to add remainder resources
		if j > len(resources) {
			j = len(resources)
		}

		var urls []string
		for _, r := range resources[i:j] {
			urls = append(urls, r.resourceURL)
		}

		batchBody, err := ac.getBatchResponseBody(urls)
		if err != nil {
			return results, refused, err
		}

		if batchBody == nil {
			for _, r := range resources[i:j] {
				results = append(results, r.results(metricOutcome{status: statusError, reason: reasonBatchFailed}, false)...)
			}
			continue
		}
		var batchData AzureBatchMetricResponse
		err = json.Unmarshal(batchBody, &batchData)
		if err != nil {
			return results, refused, err
		}

		for k, resp := range batchData.Responses {
			more, split := c.extractMetrics(ch, resources[i+k], resp.HttpStatusCode, resp.Content, done)
			if split {
				refused = append(refused, refusedRequest{resources[i+k], more})
			} else {
				results = append(results, more...)
			}
		}
	}
	return results, refused, nil
}

func (c *Collector) batchCollectMetrics(ch chan<- prometheus.Metric, resources []resourceMeta, report *collectionReport) {
	done := newPublished()

	results, refused, err := c.collectBatches(ch, resources, done)
	if err != nil {
		report.fail(err)
		ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
		return
	}

	// Azure refuses a whole request when it does not accept one of its metrics.
	// The metric definitions tell which ones have to be kept apart. A request
	// that is refused even then is repeated with one metric at a time.
	for _, split := range []func(resourceMeta) []resourceMeta{
		func(rm resourceMeta) []resourceMeta { return ac.splitRequest(rm, report) },
		ac.singles,
	} {
		requests, waiting := followUp(refused, split)
		var more []metricResult
		more, refused = c.collectExtra(ch, requests, done)
		ac.support.tookTurn(requests, refused)
		results = append(append(results, waiting...), more...)
	}

	for _, r := range c.explain(ch, results, done) {
		report.record(r.rm, r.metric, r.outcome)
	}

	// One-minute metrics have always been exported as 0 when Azure returns a
	// time stamp without a value. Dashboards and alerts rely on it, the status
	// tells the two apart. For a metric that only has larger time grains the 0
	// would be wrong.
	for _, z := range done.zeros {
		if def, _, _ := ac.support.lookup(z.rm, z.metric); def.grain == "" {
			done.export(ch, z.name, z.labels, 0)
		}
	}
}

// followUp splits refused requests up to the limit and returns the outcomes of
// those that have to wait.
func followUp(refused []refusedRequest, split func(resourceMeta) []resourceMeta) (requests []resourceMeta, waiting []metricResult) {
	ac.support.sortByTurn(refused)
	unclear := make([]resourceMeta, 0, len(refused))
	for _, r := range refused {
		unclear = append(unclear, r.rm)
	}
	ac.loadDefinitions(unclear)
	last := ""
	for _, r := range refused {
		// A resource can have several refused requests, they share its turn.
		if key := supportKey(r.rm); len(requests) < followUpLimit || key == last {
			last = key
			requests = append(requests, split(r.rm)...)
		} else {
			waiting = append(waiting, r.results...)
		}
	}
	return requests, waiting
}

// collectExtra sends follow-up requests. The values of the first requests are
// already exported, so a failure here does not fail the collection.
func (c *Collector) collectExtra(ch chan<- prometheus.Metric, resources []resourceMeta, done *published) ([]metricResult, []refusedRequest) {
	results, refused, err := c.collectBatches(ch, resources, done)
	if err == nil {
		return results, refused
	}
	log.Printf("Failed to repeat refused requests: %s", diagnosticText(err.Error()))
	answered := map[string]bool{}
	for _, r := range results {
		answered[r.rm.resourceURL] = true
	}
	for _, r := range refused {
		answered[r.rm.resourceURL] = true
	}
	for _, rm := range resources {
		if !answered[rm.resourceURL] {
			results = append(results, rm.results(metricOutcome{status: statusError, reason: reasonBatchFailed, message: diagnosticText(err.Error())}, false)...)
		}
	}
	return results, refused
}

// explain finds out why a metric has no value, using the metric definitions of
// its resource. A metric that only exists with a larger time grain than one
// minute is collected with that grain.
func (c *Collector) explain(ch chan<- prometheus.Metric, results []metricResult, done *published) []metricResult {
	var unexplained []resourceMeta
	for _, r := range results {
		if r.withoutValue() {
			unexplained = append(unexplained, r.rm)
		}
	}
	ac.support.sortByExpiry(unexplained)
	ac.loadDefinitions(unexplained)

	explained := make([]metricResult, 0, len(results))
	var coarse []resourceMeta
	for _, r := range results {
		if r.withoutValue() {
			def, defined, known := ac.support.lookup(r.rm, r.metric)
			switch {
			case defined && def.grain != "" && r.rm.grain == "" && len(coarse) < followUpLimit:
				coarse = append(coarse, r.rm.single(r.metric, def.grain))
				continue
			case r.refused && known && !defined:
				r.outcome.status, r.outcome.reason = statusUnsupported, reasonNotDefined
			case r.refused && !known && ac.support.due(r.rm):
				r.refused = false // one of the next collections reads the definitions
			case !r.refused && defined && !supportsAnyAggregation(def, r.rm.aggregations):
				r.outcome.reason = reasonAggregationUnsupported
			}
		}
		explained = append(explained, r)
	}
	more, _ := c.collectExtra(ch, coarse, done)
	explained = append(explained, more...)
	counted := map[string]bool{}
	for _, r := range explained {
		// A metric that is configured more than once is still refused only once.
		key := supportKey(r.rm) + "|" + verdictKey(r.rm, r.metric)
		if !r.refused || !counted[key] {
			ac.support.answered(r)
		}
		counted[key] = counted[key] || r.refused
	}
	return explained
}

func (c *Collector) batchLookupResources(resources []resourceMeta) ([]resourceMeta, error) {
	var updatedResources []resourceMeta
	// collect resource info in batches
	for i := 0; i < len(resources); i += batchSize {
		j := i + batchSize

		// don't forget to add remainder resources
		if j > len(resources) {
			j = len(resources)
		}

		var urls []string
		for _, r := range resources[i:j] {
			resourceType := GetResourceType(r.resourceURL)
			if resourceType == "" {
				return nil, fmt.Errorf("No type found for resource: %s", r.resourceID)
			}

			apiVersion := ac.APIVersions.findBy(resourceType)
			if apiVersion == "" {
				return nil, fmt.Errorf("No api version found for type: %s", resourceType)
			}

			subscription := fmt.Sprintf("subscriptions/%s", sc.C.Credentials.SubscriptionID)
			resourcesEndpoint := fmt.Sprintf("/%s/%s?api-version=%s", subscription, r.resourceID, apiVersion)

			urls = append(urls, resourcesEndpoint)
		}

		batchBody, err := ac.getBatchResponseBody(urls)
		if err != nil {
			return nil, err
		}

		if batchBody == nil {
			// Only azure_resource_info needs the answer, the metrics do not.
			updatedResources = append(updatedResources, resources[i:j]...)
			continue
		}
		var batchData AzureBatchLookupResponse
		err = json.Unmarshal(batchBody, &batchData)
		if err != nil {
			return nil, fmt.Errorf("Error unmarshalling response body: %v", err)
		}

		for k, resp := range batchData.Responses {
			rm := resources[i+k]
			rm.resource = resp.Content
			rm.resource.Subscription = sc.C.Credentials.SubscriptionID
			updatedResources = append(updatedResources, rm)
		}
	}
	return updatedResources, nil
}

// Collect - collect results from Azure Montior API and create Prometheus metrics.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	report := newCollectionReport()
	defer func() {
		report.finish()
		report.export(ch, sc.C.CollectionStatus)
		lastStatus.set(report)
	}()

	if err := ac.refreshAccessToken(); err != nil {
		log.Println(err)
		report.fail(err)
		ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
		return
	}

	var resources []resourceMeta
	var incompleteResources []resourceMeta

	for _, target := range sc.C.Targets {
		base := resourceMeta{resourceID: target.Resource, metricNamespace: target.MetricNamespace}
		incompleteResources = append(incompleteResources, ac.planRequests(base, target.Metrics, target.Aggregations, false, report)...)
	}

	for _, resourceGroup := range sc.C.ResourceGroups {
		filteredResources, err := ac.filteredListFromResourceGroup(resourceGroup)
		if err != nil {
			log.Printf("Failed to get resources for resource group %s and resource types %s: %v",
				resourceGroup.ResourceGroup, resourceGroup.ResourceTypes, err)
			report.fail(err)
			ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
			return
		}
		if len(filteredResources) == 0 {
			report.Empty = append(report.Empty, fmt.Sprintf("resource_group=%s resource_types=%s", resourceGroup.ResourceGroup, strings.Join(resourceGroup.ResourceTypes, ",")))
		}

		for _, f := range filteredResources {
			base := resourceMeta{resourceID: f.ID, metricNamespace: resourceGroup.MetricNamespace, resource: f}
			resources = append(resources, ac.planRequests(base, resourceGroup.Metrics, resourceGroup.Aggregations, false, report)...)
		}
	}

	resourcesCache := make(map[string][]byte)
	for _, resourceTag := range sc.C.ResourceTags {
		filteredResources, err := ac.filteredListByTag(resourceTag, resourcesCache)
		if err != nil {
			log.Printf("Failed to get resources for tag name %s, tag value %s: %v",
				resourceTag.ResourceTagName, resourceTag.ResourceTagValue, err)
			report.fail(err)
			ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
			return
		}
		if len(filteredResources) == 0 {
			report.Empty = append(report.Empty, fmt.Sprintf("resource_tag=%s:%s resource_types=%s", resourceTag.ResourceTagName, resourceTag.ResourceTagValue, strings.Join(resourceTag.ResourceTypes, ",")))
		}

		for _, f := range filteredResources {
			base := resourceMeta{resourceID: f.ID, metricNamespace: resourceTag.MetricNamespace}
			incompleteResources = append(incompleteResources, ac.planRequests(base, resourceTag.Metrics, resourceTag.Aggregations, false, report)...)
		}
	}

	completeResources, err := c.batchLookupResources(incompleteResources)
	if err != nil {
		log.Printf("Failed to get resource info: %s", err)
		report.fail(err)
		ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
		return
	}

	resources = append(resources, completeResources...)
	c.batchCollectMetrics(ch, resources, report)
	ac.support.forget()
}

func handler(w http.ResponseWriter, r *http.Request) {
	// Tells the scraping agent which pages describe this exporter.
	w.Header().Set("X-Whatap-Exporter-Pages", "/config,/status")
	registry := prometheus.NewRegistry()
	collector := &Collector{}
	registry.MustRegister(collector)
	h := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	h.ServeHTTP(w, r)
}

func main() {
	kingpin.HelpFlag.Short('h')
	kingpin.Parse()

	if *showVersion {
		fmt.Printf("azure_metrics_exporter version %s (released %s)\n", version, releaseDate)
		os.Exit(0)
	}

	if err := sc.ReloadConfig(*configFile); err != nil {
		log.Fatalf("Error loading config: %v", err)
	}

	err := ac.getAccessToken()
	if err != nil {
		log.Fatalf("Failed to get token: %v", err)
	}

	// Print list of available metric definitions for each resource to console if specified.
	if *listMetricDefinitions {
		results, err := ac.getMetricDefinitions()
		if err != nil {
			log.Fatalf("Failed to fetch metric definitions: %v", err)
		}

		for k, v := range results {
			log.Printf("Resource: %s\n\nAvailable Metrics:\n", k)
			for _, r := range v.MetricDefinitionResponses {
				log.Printf("- %s\n", r.Name.Value)
			}
		}
		os.Exit(0)
	}

	// Print list of available metric namespace for each resource to console if specified.
	if *listMetricNamespaces {
		results, err := ac.getMetricNamespaces()
		if err != nil {
			log.Fatalf("Failed to fetch metric namespaces: %v", err)
		}

		for k, v := range results {
			log.Printf("Resource: %s\n\nAvailable namespaces:\n", k)
			for _, namespace := range v.MetricNamespaceCollection {
				log.Printf("- %s\n", namespace.Properties.MetricNamespaceName)
			}
		}
		os.Exit(0)
	}

	err = ac.listAPIVersions()
	if err != nil {
		log.Fatal(err)
	}

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html>
            <head>
            <title>Azure Exporter</title>
            </head>
            <body>
            <h1>Azure Exporter</h1>
						<p><a href="/metrics">Metrics</a></p>
						<p><a href="/status">Collection status</a></p>
						<p><a href="/config">Configuration</a></p>
            </body>
            </html>`))
	})

	http.HandleFunc("/metrics", handler)
	http.HandleFunc("/status", statusHandler)
	http.HandleFunc("/config", configHandler)
	log.Printf("azure_metrics_exporter %s (released %s) listening on port %v", version, releaseDate, *listenAddress)
	if err := http.ListenAndServe(*listenAddress, nil); err != nil {
		log.Fatalf("Error starting HTTP server: %v", err)
	}
}
