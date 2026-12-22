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
	aggregations    []string
	resource        AzureResource
}

func (c *Collector) extractMetrics(ch chan<- prometheus.Metric, rm resourceMeta, httpStatusCode int, content json.RawMessage, publishedResources map[string]bool, publishedSeries map[string]bool) {
	if httpStatusCode != http.StatusOK {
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
		log.Printf("Received %d status for resource %s metrics=%s aggregations=%s code=%s message=%s URL=%s", httpStatusCode, diagnosticText(rm.resourceID), diagnosticText(rm.metrics), diagnosticText(strings.Join(rm.aggregations, ",")), diagnosticText(detail.Code), diagnosticText(detail.Message), diagnosticText(rm.resourceURL))
		return
	}
	var metricValueData AzureMetricValueResponse
	if err := json.Unmarshal(content, &metricValueData); err != nil {
		ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
		return
	}

	if len(metricValueData.Value) == 0 {
		log.Printf("Metric %v not found at target %v\n", rm.metrics, rm.resourceURL)
		return
	}

	exported := false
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
			if len(series.Data) == 0 {
				continue
			}
			metricValue := series.Data[len(series.Data)-1]
			labels := CreateResourceLabels(rm.resourceURL)
			for _, dimension := range series.Metadatavalues {
				if dimension.Name.Value != "" {
					labels[dimensionLabel(dimension.Name.Value)] = dimension.Value
				}
			}

			emit := func(suffix string, v float64) {
				name := metricName + suffix
				// A repeated series would make the whole scrape fail.
				key := seriesKey(name, labels)
				if publishedSeries[key] {
					log.Printf("Skipping repeated series %s %v at target %v\n", name, labels, rm.resourceURL)
					return
				}
				publishedSeries[key] = true
				ch <- prometheus.MustNewConstMetric(prometheus.NewDesc(name, name, nil, labels), prometheus.GaugeValue, v)
				exported = true
			}

			if hasAggregation(rm.aggregations, "Total") {
				emit("_total", metricValue.Total)
			}
			if hasAggregation(rm.aggregations, "Average") {
				emit("_average", metricValue.Average)
			}
			if hasAggregation(rm.aggregations, "Minimum") {
				emit("_min", metricValue.Minimum)
			}
			if hasAggregation(rm.aggregations, "Maximum") {
				emit("_max", metricValue.Maximum)
			}
			if hasAggregation(rm.aggregations, "Count") {
				emit("_count", metricValue.Count)
			}
		}
	}

	if !exported {
		return
	}
	if _, ok := publishedResources[rm.resource.ID]; !ok {
		infoLabels := CreateAllResourceLabelsFrom(rm)
		ch <- prometheus.MustNewConstMetric(
			prometheus.NewDesc("azure_resource_info", "Azure information available for resource", nil, infoLabels),
			prometheus.GaugeValue,
			1,
		)
		publishedResources[rm.resource.ID] = true
	}
}

func (c *Collector) batchCollectMetrics(ch chan<- prometheus.Metric, resources []resourceMeta) {
	var publishedResources = map[string]bool{}
	var publishedSeries = map[string]bool{}

	// collect metrics in batches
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
			ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
			return
		}

		if batchBody == nil {
			continue
		}
		var batchData AzureBatchMetricResponse
		err = json.Unmarshal(batchBody, &batchData)
		if err != nil {
			ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
			return
		}

		for k, resp := range batchData.Responses {
			c.extractMetrics(ch, resources[i+k], resp.HttpStatusCode, resp.Content, publishedResources, publishedSeries)
		}
	}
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
	if err := ac.refreshAccessToken(); err != nil {
		log.Println(err)
		ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
		return
	}

	var resources []resourceMeta
	var incompleteResources []resourceMeta

	for _, target := range sc.C.Targets {
		for _, group := range groupMetricsByAggregation(target.Metrics, target.Aggregations) {
			var rm resourceMeta
			rm.resourceID = target.Resource
			rm.metricNamespace = target.MetricNamespace
			rm.metrics = strings.Join(group.metricNames, ",")
			rm.aggregations = group.aggregations
			rm.resourceURL = resourceURLFrom(target.Resource, rm.metricNamespace, rm.metrics, rm.aggregations, group.dimensions, group.top)
			incompleteResources = append(incompleteResources, rm)
		}
	}

	for _, resourceGroup := range sc.C.ResourceGroups {
		groups := groupMetricsByAggregation(resourceGroup.Metrics, resourceGroup.Aggregations)

		filteredResources, err := ac.filteredListFromResourceGroup(resourceGroup)
		if err != nil {
			log.Printf("Failed to get resources for resource group %s and resource types %s: %v",
				resourceGroup.ResourceGroup, resourceGroup.ResourceTypes, err)
			ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
			return
		}

		for _, f := range filteredResources {
			for _, group := range groups {
				var rm resourceMeta
				rm.resourceID = f.ID
				rm.metricNamespace = resourceGroup.MetricNamespace
				rm.metrics = strings.Join(group.metricNames, ",")
				rm.aggregations = group.aggregations
				rm.resourceURL = resourceURLFrom(f.ID, rm.metricNamespace, rm.metrics, rm.aggregations, group.dimensions, group.top)
				rm.resource = f
				resources = append(resources, rm)
			}
		}
	}

	resourcesCache := make(map[string][]byte)
	for _, resourceTag := range sc.C.ResourceTags {
		groups := groupMetricsByAggregation(resourceTag.Metrics, resourceTag.Aggregations)

		filteredResources, err := ac.filteredListByTag(resourceTag, resourcesCache)
		if err != nil {
			log.Printf("Failed to get resources for tag name %s, tag value %s: %v",
				resourceTag.ResourceTagName, resourceTag.ResourceTagValue, err)
			ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
			return
		}

		for _, f := range filteredResources {
			for _, group := range groups {
				var rm resourceMeta
				rm.resourceID = f.ID
				rm.metricNamespace = resourceTag.MetricNamespace
				rm.metrics = strings.Join(group.metricNames, ",")
				rm.aggregations = group.aggregations
				rm.resourceURL = resourceURLFrom(f.ID, rm.metricNamespace, rm.metrics, rm.aggregations, group.dimensions, group.top)
				incompleteResources = append(incompleteResources, rm)
			}
		}
	}

	completeResources, err := c.batchLookupResources(incompleteResources)
	if err != nil {
		log.Printf("Failed to get resource info: %s", err)
		ch <- prometheus.NewInvalidMetric(azureErrorDesc, err)
		return
	}

	resources = append(resources, completeResources...)
	c.batchCollectMetrics(ch, resources)
}

func handler(w http.ResponseWriter, r *http.Request) {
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
            </body>
            </html>`))
	})

	http.HandleFunc("/metrics", handler)
	log.Printf("azure_metrics_exporter %s (released %s) listening on port %v", version, releaseDate, *listenAddress)
	if err := http.ListenAndServe(*listenAddress, nil); err != nil {
		log.Fatalf("Error starting HTTP server: %v", err)
	}
}
