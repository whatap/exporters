// Package ociapi is a small client for the two OCI Monitoring REST operations
// the exporter needs: SummarizeMetricsData and ListMetrics. It uses the Go
// standard library only and signs every request through model.Signer.
//
// The package never logs. Errors name the operation, the HTTP status and the
// OCI error code only: no OCID, no URL query and no response body.
package ociapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/whatap/oci_metrics_exporter/model"
)

const (
	opSummarize = "SummarizeMetricsData"
	opList      = "ListMetrics"

	summarizePath = "/20180401/metrics/actions/summarizeMetricsData"
	listPath      = "/20180401/metrics/actions/listMetrics"

	defaultTimeout   = 30 * time.Second
	defaultRPS       = 5.0
	maxRPS           = 10.0
	defaultRetries   = 2
	maxRetryWait     = 30 * time.Second
	maxResponseBytes = 32 << 20 // 32 MiB
	maxErrorBytes    = 64 << 10
	listPageLimit    = "1000"
	maxListPages     = 200
	maxPageTokenLen  = 4096
	nextPageHeader   = "opc-next-page"
	timeLayout       = "2006-01-02T15:04:05Z"
)

var (
	regionRE     = regexp.MustCompile(`^[a-z]{2,}-[a-z]+-[0-9]+$`)
	ocidRE       = regexp.MustCompile(`^ocid1\.[a-z0-9]+\.[a-z0-9-]*\.[a-z0-9-]*\.[a-z0-9._-]+$`)
	nameRE       = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	intervalRE   = regexp.MustCompile(`^[1-9][0-9]*[mhd]$`)
	percentileRE = regexp.MustCompile(`^p([1-9][0-9]?)(?:\.([0-9]{1,6}))?$`)
	errorCodeRE  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)
)

// Options configures a Client. Only Signer is required.
type Options struct {
	// Signer signs every request with the exact body bytes that are sent.
	Signer model.Signer
	// HTTPClient is copied; the copy never follows redirects. The default
	// has a 30 s timeout.
	HTTPClient *http.Client
	// Endpoint returns the base URL for a region. The default is
	// https://telemetry.<region>.oraclecloud.com.
	Endpoint func(region string) string
	// MaxRequestsPerSecond is shared by all requests of one Client.
	// Values <= 0 mean 5; values above 10 are capped at 10.
	MaxRequestsPerSecond float64
	// MaxRetries is the number of retries after a 429 or 5xx response.
	// 0 means the default of 2; a negative value disables retries.
	MaxRetries int
	// Sleep waits for d or until ctx is done. The default uses a timer.
	Sleep func(context.Context, time.Duration) error
}

// Error is a non-2xx answer of the OCI Monitoring service.
type Error struct {
	Operation string // SummarizeMetricsData or ListMetrics
	Status    int    // HTTP status code
	Code      string // OCI error code from the JSON error body, may be empty
}

// Error implements error. The text holds the operation, the status and the
// OCI error code only.
func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("ociapi: %s: HTTP %d (%s)", e.Operation, e.Status, e.Code)
	}
	return fmt.Sprintf("ociapi: %s: HTTP %d", e.Operation, e.Status)
}

// Client calls the OCI Monitoring REST API. It is safe for concurrent use.
type Client struct {
	signer   model.Signer
	hc       *http.Client
	endpoint func(region string) string
	retries  int
	sleep    func(context.Context, time.Duration) error
	now      func() time.Time
	maxBody  int64
	interval time.Duration // minimum spacing between two requests

	gate chan struct{}
	next time.Time // earliest start time of the next request
}

var _ model.API = (*Client)(nil)

// New returns a Client for o.
func New(o Options) (*Client, error) {
	if o.Signer == nil {
		return nil, errors.New("ociapi: Options.Signer is required")
	}
	hc := &http.Client{Timeout: defaultTimeout}
	if o.HTTPClient != nil {
		cp := *o.HTTPClient
		hc = &cp
	}
	// Signed requests must never be replayed to a redirect target.
	hc.CheckRedirect = noRedirect

	rps := o.MaxRequestsPerSecond
	if !(rps > 0) { // also catches NaN
		rps = defaultRPS
	}
	if rps > maxRPS {
		rps = maxRPS
	}

	spacing, ok := model.RequestSpacing(rps)
	if !ok {
		return nil, errors.New("ociapi: request interval out of range")
	}

	retries := o.MaxRetries
	switch {
	case retries < 0:
		retries = 0
	case retries == 0:
		retries = defaultRetries
	}

	c := &Client{
		signer:   o.Signer,
		gate:     make(chan struct{}, 1),
		hc:       hc,
		endpoint: o.Endpoint,
		retries:  retries,
		sleep:    o.Sleep,
		now:      time.Now,
		maxBody:  maxResponseBytes,
		interval: spacing,
	}
	if c.endpoint == nil {
		c.endpoint = defaultEndpoint
	}
	if c.sleep == nil {
		c.sleep = sleepContext
	}
	return c, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func defaultEndpoint(region string) string {
	return "https://telemetry." + region + ".oraclecloud.com"
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type summarizeRequest struct {
	Namespace string `json:"namespace"`
	Query     string `json:"query"`
	StartTime string `json:"startTime"`
	EndTime   string `json:"endTime"`
	// Resolution equals the MQL interval, so OCI returns one datapoint per
	// interval on interval boundaries instead of a sliding window every minute.
	Resolution    string `json:"resolution"`
	ResourceGroup string `json:"resourceGroup,omitempty"`
}

type listRequest struct {
	Namespace string `json:"namespace,omitempty"`
}

type wirePoint struct {
	Timestamp *string  `json:"timestamp"`
	Value     *float64 `json:"value"`
}

type wireStream struct {
	Namespace     string            `json:"namespace"`
	ResourceGroup string            `json:"resourceGroup"`
	CompartmentID string            `json:"compartmentId"`
	Name          string            `json:"name"`
	Dimensions    map[string]string `json:"dimensions"`
	Points        []*wirePoint      `json:"aggregatedDatapoints"`
}

type wireMetric struct {
	Namespace     string            `json:"namespace"`
	ResourceGroup string            `json:"resourceGroup"`
	CompartmentID string            `json:"compartmentId"`
	Name          string            `json:"name"`
	Dimensions    map[string]string `json:"dimensions"`
}

// Summarize runs one SummarizeMetricsData request for q. It returns an error
// and no streams when anything about the request or the response is wrong.
func (c *Client) Summarize(ctx context.Context, q model.Query) ([]model.Stream, error) {
	if err := validateTarget(q.Region, q.CompartmentID); err != nil {
		return nil, opError(opSummarize, err)
	}
	if !validName(q.Namespace) {
		return nil, opError(opSummarize, errors.New("invalid namespace"))
	}
	if !model.ValidResourceGroup(q.ResourceGroup) {
		return nil, opError(opSummarize, errors.New("invalid resource group"))
	}
	mql, err := buildMQL(q.Metric, q.Interval, q.Statistic)
	if err != nil {
		return nil, opError(opSummarize, err)
	}
	if q.Start.IsZero() || q.End.IsZero() || !q.End.After(q.Start) {
		return nil, opError(opSummarize, errors.New("invalid time window"))
	}

	body, err := json.Marshal(summarizeRequest{
		Namespace:     q.Namespace,
		Query:         mql,
		StartTime:     q.Start.UTC().Format(timeLayout),
		EndTime:       q.End.UTC().Format(timeLayout),
		Resolution:    q.Interval,
		ResourceGroup: q.ResourceGroup,
	})
	if err != nil {
		return nil, opError(opSummarize, errors.New("encode request"))
	}
	query := url.Values{
		"compartmentId":          {q.CompartmentID},
		"compartmentIdInSubtree": {strconv.FormatBool(q.InSubtree)},
	}

	data, next, err := c.do(ctx, opSummarize, q.Region, summarizePath, query, body)
	if err != nil {
		return nil, err
	}
	if next != "" {
		return nil, opError(opSummarize, errors.New("unexpected "+nextPageHeader+" header, result would be partial"))
	}
	streams, err := decodeStreams(data)
	if err != nil {
		return nil, opError(opSummarize, err)
	}
	// One simple MQL expression, one source metric. Never relabel a stream
	// from another query, resource group or compartment as the requested one.
	for _, s := range streams {
		if s.Namespace != q.Namespace || s.Name != q.Metric || s.CompartmentID == "" ||
			(!q.InSubtree && s.CompartmentID != q.CompartmentID) ||
			(q.ResourceGroup != "" && s.ResourceGroup != q.ResourceGroup) {
			return nil, opError(opSummarize, errors.New("unexpected stream identity"))
		}
	}
	return streams, nil
}

// ListMetrics lists the metric definitions of one namespace, or of every
// namespace of the compartment when namespace is empty. It follows
// opc-next-page for at most 200 pages.
func (c *Client) ListMetrics(ctx context.Context, region, compartmentID, namespace string, inSubtree bool) ([]model.MetricRef, error) {
	if err := validateTarget(region, compartmentID); err != nil {
		return nil, opError(opList, err)
	}
	if namespace != "" && !validName(namespace) {
		return nil, opError(opList, errors.New("invalid namespace"))
	}
	body, err := json.Marshal(listRequest{Namespace: namespace})
	if err != nil {
		return nil, opError(opList, errors.New("encode request"))
	}

	out := []model.MetricRef{}
	seenPages := make(map[string]bool)
	page := ""
	for n := 0; n < maxListPages; n++ {
		query := url.Values{
			"compartmentId":          {compartmentID},
			"compartmentIdInSubtree": {strconv.FormatBool(inSubtree)},
			"limit":                  {listPageLimit},
		}
		if page != "" {
			query.Set("page", page)
		}
		data, next, err := c.do(ctx, opList, region, listPath, query, body)
		if err != nil {
			return nil, err
		}
		refs, err := decodeMetricRefs(data)
		if err != nil {
			return nil, opError(opList, err)
		}
		out = append(out, refs...)
		if next == "" {
			return out, nil
		}
		if len(next) > maxPageTokenLen {
			return nil, opError(opList, errors.New("page token too long"))
		}
		if seenPages[next] {
			return nil, opError(opList, errors.New("repeated page token"))
		}
		seenPages[next] = true
		page = next
	}
	return nil, opError(opList, fmt.Errorf("more than %d pages", maxListPages))
}

// do sends one signed POST with rate limiting and retries. It returns the
// response body of a 2xx answer and the opc-next-page header.
func (c *Client) do(ctx context.Context, op, region, path string, query url.Values, body []byte) ([]byte, string, error) {
	target, err := c.targetURL(region, path, query)
	if err != nil {
		return nil, "", opError(op, err)
	}
	for attempt := 0; ; attempt++ {
		if err := c.throttle(ctx); err != nil {
			return nil, "", opError(op, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
		if err != nil {
			return nil, "", opError(op, errors.New("build request"))
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if err := c.signer.Sign(req, body); err != nil {
			return nil, "", opError(op, fmt.Errorf("sign request: %w", err))
		}

		resp, err := c.hc.Do(req)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, "", opError(op, cerr)
			}
			// *url.Error prints the full URL with its query; keep the cause only.
			var uerr *url.Error
			if errors.As(err, &uerr) {
				err = uerr.Err
			}
			// net/http quotes a header it cannot parse. That text is not ours.
			if strings.Contains(err.Error(), "ocid1.") {
				err = errors.New("malformed response")
			}
			return nil, "", opError(op, fmt.Errorf("request failed: %w", err))
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			data, rerr := readLimited(resp.Body, c.maxBody)
			resp.Body.Close()
			if rerr != nil {
				if cerr := ctx.Err(); cerr != nil {
					return nil, "", opError(op, cerr)
				}
				return nil, "", opError(op, rerr)
			}
			return data, resp.Header.Get(nextPageHeader), nil
		}

		// Everything else, 3xx included, is an error.
		apiErr := &Error{Operation: op, Status: resp.StatusCode, Code: readErrorCode(resp.Body)}
		retryAfter := resp.Header.Get("retry-after")
		resp.Body.Close()
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt < c.retries {
			if err := c.sleep(ctx, retryWait(attempt, retryAfter)); err != nil {
				return nil, "", opError(op, err)
			}
			continue
		}
		return nil, "", apiErr
	}
}

// throttle serializes admission, not the HTTP requests. Waiters can cancel
// both while queued and while sleeping without consuming future slots.
func (c *Client) throttle(ctx context.Context) error {
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	start := c.now()
	if wait := c.next.Sub(start); wait > 0 {
		if err := c.sleep(ctx, wait); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// A delayed wake-up must not allow a burst of catch-up requests.
		start = c.now()
		if start.Before(c.next) {
			start = c.next
		}
	}
	c.next = start.Add(c.interval)
	return nil
}

func (c *Client) targetURL(region, path string, query url.Values) (string, error) {
	u, err := url.Parse(c.endpoint(region))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid endpoint")
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawPath = ""
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// retryWait is 1 s, 2 s, 4 s ... capped at 30 s, or the retry-after header
// in whole seconds when it is present and valid.
func retryWait(attempt int, retryAfter string) time.Duration {
	if s := strings.TrimSpace(retryAfter); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			if n > int(maxRetryWait/time.Second) {
				return maxRetryWait
			}
			return time.Duration(n) * time.Second
		}
	}
	if attempt >= 5 {
		return maxRetryWait
	}
	return time.Second << uint(attempt)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errors.New("read response failed")
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response larger than %d bytes", limit)
	}
	return data, nil
}

// readErrorCode returns the OCI error code of a JSON error body, or "" when
// there is none or it does not look like a code (letters and digits only, so
// an identifier can never end up in an error text).
func readErrorCode(r io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(r, maxErrorBytes))
	if err != nil {
		return ""
	}
	var e struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(data, &e) != nil || !errorCodeRE.MatchString(e.Code) {
		return ""
	}
	return e.Code
}

func opError(op string, err error) error {
	return fmt.Errorf("ociapi: %s: %w", op, err)
}

func validateTarget(region, compartmentID string) error {
	if len(region) > 64 || !regionRE.MatchString(region) {
		return errors.New("invalid region")
	}
	if compartmentID == "" || len(compartmentID) > 255 || !ocidRE.MatchString(compartmentID) {
		return errors.New("invalid compartment id")
	}
	return nil
}

func validName(s string) bool {
	return len(s) <= 255 && nameRE.MatchString(s)
}

// buildMQL returns <Metric>[<interval>].<statistic>() after validating every part.
func buildMQL(metric, interval, statistic string) (string, error) {
	if !validName(metric) {
		return "", errors.New("invalid metric")
	}
	if len(interval) > 8 || !intervalRE.MatchString(interval) {
		return "", errors.New("invalid interval")
	}
	call, err := statisticCall(statistic)
	if err != nil {
		return "", err
	}
	return metric + "[" + interval + "]." + call, nil
}

// statisticCall maps a statistic to its MQL call: mean to mean(), p95 to
// percentile(0.95), p99.9 to percentile(0.999).
func statisticCall(statistic string) (string, error) {
	switch statistic {
	case "mean", "sum", "max", "min", "count", "rate":
		return statistic + "()", nil
	}
	m := percentileRE.FindStringSubmatch(statistic)
	if m == nil {
		return "", errors.New("invalid statistic")
	}
	whole := m[1]
	if len(whole) == 1 {
		whole = "0" + whole
	}
	// whole is 01..99, so at least one digit survives the trim.
	return "percentile(0." + strings.TrimRight(whole+m[2], "0") + ")", nil
}

// decodeArray decodes data, which must be exactly one JSON value, into v.
// The error never carries a part of the body.
func decodeArray(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		return errors.New("malformed response")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("malformed response: trailing data")
	}
	return nil
}

func decodeStreams(data []byte) ([]model.Stream, error) {
	var wire []*wireStream
	if err := decodeArray(data, &wire); err != nil {
		return nil, err
	}
	if wire == nil {
		return nil, errors.New("malformed response: not an array")
	}
	out := make([]model.Stream, 0, len(wire))
	for _, w := range wire {
		if w == nil {
			return nil, errors.New("malformed response: null stream")
		}
		s := model.Stream{
			Namespace:     w.Namespace,
			Name:          w.Name,
			CompartmentID: w.CompartmentID,
			ResourceGroup: w.ResourceGroup,
			Dimensions:    w.Dimensions,
			Points:        make([]model.Point, 0, len(w.Points)),
		}
		if w.Dimensions == nil || w.Points == nil {
			return nil, errors.New("malformed response: missing dimensions or datapoints")
		}
		for _, p := range w.Points {
			if p == nil || p.Timestamp == nil || p.Value == nil {
				return nil, errors.New("malformed response: datapoint without timestamp or value")
			}
			ts, err := time.Parse(time.RFC3339, *p.Timestamp)
			if err != nil {
				return nil, errors.New("malformed response: invalid datapoint timestamp")
			}
			if math.IsNaN(*p.Value) || math.IsInf(*p.Value, 0) {
				return nil, errors.New("malformed response: non-finite datapoint value")
			}
			s.Points = append(s.Points, model.Point{Time: ts.UTC(), Value: *p.Value})
		}
		sort.SliceStable(s.Points, func(i, j int) bool { return s.Points[i].Time.Before(s.Points[j].Time) })
		out = append(out, s)
	}
	return out, nil
}

func decodeMetricRefs(data []byte) ([]model.MetricRef, error) {
	var wire []*wireMetric
	if err := decodeArray(data, &wire); err != nil {
		return nil, err
	}
	if wire == nil {
		return nil, errors.New("malformed response: not an array")
	}
	out := make([]model.MetricRef, 0, len(wire))
	for _, w := range wire {
		if w == nil || !validName(w.Name) {
			return nil, errors.New("malformed response: invalid metric name")
		}
		ref := model.MetricRef{
			Namespace:     w.Namespace,
			Name:          w.Name,
			CompartmentID: w.CompartmentID,
			ResourceGroup: w.ResourceGroup,
			Dimensions:    w.Dimensions,
		}
		if ref.Dimensions == nil {
			ref.Dimensions = map[string]string{}
		}
		out = append(out, ref)
	}
	return out, nil
}
