package main

import (
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/RobustPerception/azure_metrics_exporter/config"
)

var (
	// resource component positions in a ResourceURL
	resourceGroupPosition      = 4
	resourceNamePosition       = 8
	subResourceNamePosition    = 10
	resourceTypeSuffixPosition = 9
	resourceTypePosition       = 7
	resourceTypePrefixPosition = 6
	invalidLabelChars          = regexp.MustCompile(`[^a-zA-Z0-9_]+`)
)

// PrintPrettyJSON - Prints structs nicely for debugging.
func PrintPrettyJSON(input map[string]interface{}) {
	out, err := json.MarshalIndent(input, "", "\t")
	if err != nil {
		log.Fatalf("Error indenting JSON: %v", err)
	}
	fmt.Println(string(out))
}

// GetTimes - Returns the endTime and startTime used for querying Azure Metrics API
func GetTimes() (string, string) {
	// Make sure we are using UTC
	now := time.Now().UTC()

	// Use query delay of 3 minutes when querying for latest metric data
	endTime := now.Add(time.Minute * time.Duration(-3)).Format(time.RFC3339)
	startTime := now.Add(time.Minute * time.Duration(-4)).Format(time.RFC3339)
	return endTime, startTime
}

// metricTimes returns the time range of a metrics request. A metric with a time
// grain larger than one minute needs a range that holds some of its intervals.
func metricTimes(grain string) (string, string) {
	endTime, startTime := GetTimes()
	if d, ok := timeGrains[grain]; ok && d > time.Minute {
		end := time.Now().UTC().Add(-3 * time.Minute)
		return end.Format(time.RFC3339), end.Add(-coarseGrainLookback * d).Format(time.RFC3339)
	}
	return endTime, startTime
}

// aggregationSuffixes maps an Azure aggregation to the suffix of the metric name.
var aggregationSuffixes = []struct{ name, suffix string }{
	{"Total", "_total"},
	{"Average", "_average"},
	{"Minimum", "_min"},
	{"Maximum", "_max"},
	{"Count", "_count"},
}

// value returns the value of an aggregation, nil when Azure did not return one.
func (p metricPoint) value(aggregation string) *float64 {
	switch aggregation {
	case "Total":
		return p.Total
	case "Average":
		return p.Average
	case "Minimum":
		return p.Minimum
	case "Maximum":
		return p.Maximum
	case "Count":
		return p.Count
	}
	return nil
}

func (p metricPoint) hasValue(aggregations []string) bool {
	for _, a := range aggregations {
		if p.value(a) != nil {
			return true
		}
	}
	return false
}

// latestPoint returns the point to export and whether it carries a value. With
// skipEmpty it is the last point that has one: the newest intervals of a metric
// with a large time grain are often still empty.
func latestPoint(points []metricPoint, aggregations []string, skipEmpty bool) (*metricPoint, bool) {
	for i := len(points) - 1; i >= 0; i-- {
		if hasValue := points[i].hasValue(aggregations); hasValue || !skipEmpty {
			return &points[i], hasValue
		}
	}
	return nil, false
}

// CreateResourceLabels - Returns resource labels for a given resource URL.
func CreateResourceLabels(resourceURL string) map[string]string {
	labels := make(map[string]string)
	resource := strings.Split(resourceURL, "/")

	labels["resource_group"] = resource[resourceGroupPosition]
	labels["resource_name"] = resource[resourceNamePosition]
	labels["resource_type"] = GetResourceType(resourceURL)
	if len(resource) > 13 {
		labels["sub_resource_name"] = resource[subResourceNamePosition]
	}
	return labels
}

// GetResourceType returns the resource type with the namespace
func GetResourceType(resourceURL string) string {
	resource := strings.Split(resourceURL, "/")
	var str strings.Builder
	str.WriteString(resource[resourceTypePrefixPosition])
	str.WriteString("/")
	str.WriteString(resource[resourceTypePosition])
	if len(resource) > 13 {
		str.WriteString("/")
		str.WriteString(resource[resourceTypeSuffixPosition])
	}
	return str.String()
}

func CreateAllResourceLabelsFrom(rm resourceMeta) map[string]string {
	formatTag := "pretty"
	labels := make(map[string]string)

	for k, v := range rm.resource.Tags {
		k = strings.ToLower(k)
		k = "tag_" + k
		k = invalidLabelChars.ReplaceAllString(k, "_")
		labels[k] = v
	}

	// create a label for each field of the resource
	val := reflect.ValueOf(rm.resource)
	for i := 0; i < val.NumField(); i++ {
		field := val.Field(i)
		tag := reflect.TypeOf(rm.resource).Field(i).Tag.Get(formatTag)
		if field.Kind() == reflect.String && tag != "" {
			labels[tag] = field.String()
		}
	}

	// Most labels are handled by iterating over the fields of resourceMeta.AzureResource.
	// Their tag values are used as label keys.
	// To keep coherence with the metric labels, we create "resource_group",  "resource_name"
	// and "sub_resource_name" by invoking CreateResourceLabels.
	resourceLabels := CreateResourceLabels(rm.resourceURL)
	for k, v := range resourceLabels {
		labels[k] = v
	}
	return labels
}

func hasAggregation(aggregations []string, aggregation string) bool {
	if len(aggregations) == 0 {
		return true
	}

	for _, aggr := range aggregations {
		if aggr == aggregation {
			return true
		}
	}
	return false
}

func filterAggregations(aggregations []string) []string {
	base := []string{"Total", "Average", "Minimum", "Maximum"}
	if len(aggregations) > 0 {
		return aggregations
	}
	return base
}

// effectiveAggregations returns the aggregations of a metric. Metrics without
// their own aggregations use the resource-level fallback.
func effectiveAggregations(m config.Metric, resourceAggregations []string) []string {
	if len(m.Aggregations) > 0 {
		return filterAggregations(m.Aggregations)
	}
	return filterAggregations(resourceAggregations)
}

// metricGroup represents metrics that can share one Azure Monitor request:
// same aggregation set, same dimensions to split by, same top and time grain.
type metricGroup struct {
	metricNames  []string
	aggregations []string
	dimensions   []string
	top          int
	grain        string
	// Azure refused these metrics last time, or their resource has no
	// definition of them. A refusal must not cost the metrics that work.
	suspect bool
}

// plannedMetric is a configured metric and how to ask for it.
type plannedMetric struct {
	config.Metric
	grain   string // time grain, empty for one minute
	suspect bool   // see metricGroup
	chunk   int    // metrics of different chunks never share a request
}

// groupMetricsByAggregation groups metrics by their effective aggregation,
// dimensions and top. A dimension filter applies to every metric in a request,
// so metrics split by different dimensions (or not split) never share one.
func groupMetricsByAggregation(metrics []config.Metric, resourceAggregations []string) []metricGroup {
	planned := make([]plannedMetric, 0, len(metrics))
	for _, m := range metrics {
		planned = append(planned, plannedMetric{Metric: m})
	}
	return groupMetrics(planned, resourceAggregations)
}

// groupMetrics also separates metrics by time grain and chunk, and suspects from
// others.
func groupMetrics(metrics []plannedMetric, resourceAggregations []string) []metricGroup {
	groups := make(map[string]*metricGroup)
	var order []string

	for _, m := range metrics {
		aggr := effectiveAggregations(m.Metric, resourceAggregations)
		key := strings.Join(aggr, ",") + "|" + strings.Join(m.Dimensions, ",") + "|" + strconv.Itoa(m.Top) + "|" + m.grain + "|" + strconv.FormatBool(m.suspect) + "|" + strconv.Itoa(m.chunk)
		if g, ok := groups[key]; ok {
			g.metricNames = append(g.metricNames, m.Name)
		} else {
			order = append(order, key)
			groups[key] = &metricGroup{
				metricNames:  []string{m.Name},
				aggregations: aggr,
				dimensions:   m.Dimensions,
				top:          m.Top,
				grain:        m.grain,
				suspect:      m.suspect,
			}
		}
	}

	result := make([]metricGroup, 0, len(groups))
	for _, key := range order {
		g := *groups[key]
		names := g.metricNames
		for i := 0; i < len(names); i += batchSize {
			j := i + batchSize
			if j > len(names) {
				j = len(names)
			}
			g.metricNames = names[i:j]
			result = append(result, g)
		}
	}
	return result
}

// dimensionLabel returns the Prometheus label name for an Azure dimension.
// Azure may return dimension names lowercased, so the label is always lowercase.
func dimensionLabel(name string) string {
	return "dimension_" + invalidLabelChars.ReplaceAllString(strings.ToLower(name), "_")
}

// seriesKey identifies one exported series by name and label set.
func seriesKey(name string, labels map[string]string) string {
	pairs := make([]string, 0, len(labels))
	for k, v := range labels {
		pairs = append(pairs, k+"\xff"+v)
	}
	sort.Strings(pairs)
	return name + "\xfe" + strings.Join(pairs, "\xfe")
}
