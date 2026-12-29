// Package model holds the types shared by the OCI Monitoring API client, the
// request signer, the configuration loader and the collector. Packages depend
// on model and not on each other.
package model

import (
	"context"
	"net/http"
	"time"
)

// Signer adds the OCI request-signature headers (Authorization, Date, and for
// requests with a body Content-Length, Content-Type and X-Content-SHA256) to r.
// body is the exact request body and is nil for requests without one.
type Signer interface {
	Sign(r *http.Request, body []byte) error
}

// Job is one query the collector runs every round: one metric and statistic
// of one namespace in one compartment and region.
type Job struct {
	Region        string // OCI region identifier, for example ap-seoul-1
	CompartmentID string // compartment OCID
	InSubtree     bool   // also read child compartments (valid for the tenancy root only)
	Namespace     string // for example oci_computeagent
	ResourceGroup string // optional
	Metric        string // for example CpuUtilization
	Statistic     string // MQL statistic: mean, sum, max, min, count, rate or pNN
}

// Query is one SummarizeMetricsData request: Job plus the interval and window.
type Query struct {
	Job
	Interval string    // MQL interval, for example 5m
	Start    time.Time // inclusive
	End      time.Time // exclusive
}

// Point is one aggregated datapoint as returned by OCI.
type Point struct {
	Time  time.Time
	Value float64
}

// Stream is one metric stream of a SummarizeMetricsData response.
type Stream struct {
	Namespace     string
	Name          string
	CompartmentID string
	ResourceGroup string
	Dimensions    map[string]string
	Points        []Point // ascending by time
}

// MetricRef is one entry of a ListMetrics response.
type MetricRef struct {
	Namespace     string
	Name          string
	CompartmentID string
	ResourceGroup string
	Dimensions    map[string]string
}

// API is the part of the OCI Monitoring service the exporter uses.
type API interface {
	// Summarize returns every metric stream that matches q. It returns an
	// error instead of a partial result.
	Summarize(ctx context.Context, q Query) ([]Stream, error)
	// ListMetrics returns the metric definitions of one namespace. An empty
	// namespace lists every namespace of the compartment.
	ListMetrics(ctx context.Context, region, compartmentID, namespace string, inSubtree bool) ([]MetricRef, error)
}
