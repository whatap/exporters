package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RobustPerception/azure_metrics_exporter/config"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// azureMetric is how the simulated Azure treats one metric of a resource.
type azureMetric struct {
	grains       []string
	aggregations []string
	points       string // JSON of the data points, one point with total and average 7 by default
}

// azureRules answers like Azure Monitor: one metric that is not defined, or not
// available in the requested interval, makes it reject the whole request.
type azureRules struct {
	mu          sync.Mutex
	metrics     map[string]map[string]azureMetric // resource path -> metric
	resources   []string                          // JSON of the resource list
	definitions func(resource string) (int, string)
	respond     func(u *url.URL) (int, string)

	requests       []*url.URL // metric requests
	definitionURLs []*url.URL
	listFilters    []string
}

const oneMinute = "PT1M"

func (a *azureRules) definitionList(resource string) string {
	var out []string
	for name, m := range a.metrics[resource] {
		grains, aggregations := m.grains, m.aggregations
		if grains == nil {
			grains = []string{oneMinute, "PT5M", "PT1H"}
		}
		if aggregations == nil {
			aggregations = []string{"Total", "Average"}
		}
		var availabilities []string
		for _, g := range grains {
			availabilities = append(availabilities, fmt.Sprintf(`{"timeGrain":%q,"retention":"P93D"}`, g))
		}
		list, _ := json.Marshal(aggregations)
		out = append(out, fmt.Sprintf(`{"name":{"value":%q},"supportedAggregationTypes":%s,"metricAvailabilities":[%s]}`, name, list, strings.Join(availabilities, ",")))
	}
	return `{"value":[` + strings.Join(out, ",") + `]}`
}

func (a *azureRules) answer(u *url.URL) (int, string) {
	resource, call, _ := strings.Cut(strings.TrimPrefix(u.Path, "/subscriptions/sub"), "/providers/microsoft.insights/")
	switch call {
	case "metricDefinitions":
		a.definitionURLs = append(a.definitionURLs, u)
		if a.definitions != nil {
			if status, body := a.definitions(resource); status != 0 {
				return status, body
			}
		}
		return 200, a.definitionList(resource)
	case "metrics":
		a.requests = append(a.requests, u)
		if a.respond != nil {
			if status, body := a.respond(u); status != 0 {
				return status, body
			}
		}
		interval := u.Query().Get("interval")
		if interval == "" {
			interval = oneMinute
		}
		var values []string
		for _, name := range strings.Split(u.Query().Get("metricnames"), ",") {
			m, ok := a.metrics[resource][name]
			if !ok {
				return 400, fmt.Sprintf(`{"code":"BadRequest","message":"Failed to find metric configuration for metric: %s"}`, name)
			}
			if m.grains != nil && !containsFold(m.grains, interval) {
				return 400, fmt.Sprintf(`{"code":"BadRequest","message":"Time grain %s is not supported for metric: %s"}`, interval, name)
			}
			points := m.points
			if points == "" {
				points = `{"timeStamp":"t","total":7,"average":7}`
			}
			values = append(values, fmt.Sprintf(`{"name":{"value":%q},"unit":"Count","timeseries":[{"data":[%s]}]}`, name, points))
		}
		return 200, `{"value":[` + strings.Join(values, ",") + `]}`
	}
	return 200, fmt.Sprintf(`{"id":%q,"name":"n","type":"t","location":"koreacentral"}`, u.Path)
}

func (a *azureRules) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/oauth2/token"):
		fmt.Fprintf(w, `{"access_token":"synthetic-token","expires_on":"%d"}`, time.Now().Add(time.Hour).Unix())
	case strings.HasSuffix(r.URL.Path, "/resources"):
		a.listFilters = append(a.listFilters, r.URL.Query().Get("$filter"))
		fmt.Fprintf(w, `{"value":[%s]}`, strings.Join(a.resources, ","))
	case r.URL.Path == "/batch":
		var body batchBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		var responses []string
		for _, req := range body.Requests {
			u, _ := url.Parse(req.RelativeURL)
			status, content := a.answer(u)
			responses = append(responses, fmt.Sprintf(`{"httpStatusCode":%d,"content":%s}`, status, content))
		}
		fmt.Fprintf(w, `{"responses":[%s]}`, strings.Join(responses, ","))
	default:
		http.NotFound(w, r)
	}
}

// names returns the metric names of the requests since the last call, sorted,
// with the interval when one was given.
func (a *azureRules) names() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	names := []string{}
	for _, u := range a.requests {
		name := u.Query().Get("metricnames")
		if i := u.Query().Get("interval"); i != "" {
			name += "@" + i
		}
		names = append(names, name)
	}
	sort.Strings(names)
	a.requests = nil
	return names
}

type testRun struct {
	t     *testing.T
	clock time.Time
}

func startAzure(t *testing.T, a *azureRules, c config.Config) *testRun {
	t.Helper()
	oldConfig, oldClient, oldStatus := sc.C, ac, lastStatus
	t.Cleanup(func() { sc.C, ac, lastStatus = oldConfig, oldClient, oldStatus })
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	c.ActiveDirectoryAuthorityURL, c.ResourceManagerURL = srv.URL, srv.URL
	c.Credentials = config.Credentials{SubscriptionID: "sub", TenantID: "tenant", ClientID: "client", ClientSecret: "hidden-secret"}
	sc.C, ac, lastStatus = &c, NewAzureClient(), &statusHolder{}
	ac.APIVersions = APIVersionMap{
		"Microsoft.DBforPostgreSQL/flexibleServers":      "2024-01-01",
		"Microsoft.Storage/storageAccounts/fileServices": "2024-01-01",
	}
	run := &testRun{t: t, clock: time.Now()}
	ac.support.now = func() time.Time { return run.clock }
	return run
}

func (r *testRun) scrape() []*dto.MetricFamily {
	r.t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(&Collector{})
	families, err := reg.Gather()
	if err != nil {
		r.t.Fatalf("scrape failed: %v", err)
	}
	return families
}

func value(families []*dto.MetricFamily, name string) string {
	for _, f := range families {
		if f.GetName() == name {
			var out []string
			for _, m := range f.GetMetric() {
				out = append(out, fmt.Sprint(m.GetGauge().GetValue()))
			}
			sort.Strings(out)
			return strings.Join(out, " ")
		}
	}
	return "missing"
}

func statusOf(metric string) string {
	for _, m := range lastStatus.get().Metrics {
		if m.Metric == metric {
			return strings.TrimSuffix(m.Status+" "+m.Reason, " ")
		}
	}
	return "missing"
}

func expect(t *testing.T, what string, got, want interface{}) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s\ngot:  %v\nwant: %v", what, got, want)
	}
}

const (
	pgServer    = "/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/db"
	fileService = "/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/files/fileServices/default"
)

func metricList(aggregation string, names ...string) (metrics []config.Metric) {
	for _, n := range names {
		metrics = append(metrics, config.Metric{Name: n, Aggregations: []string{aggregation}})
	}
	return metrics
}

func TestUnsupportedMetricDoesNotCostTheOthers(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu_percent": {}, "memory_percent": {}}}}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{
		Resource: pgServer, Metrics: metricList("Average", "cpu_percent", "platform_cpu_percent", "memory_percent"),
	}}})

	families := run.scrape()
	expect(t, "cpu", value(families, "cpu_percent_count_average"), "7")
	expect(t, "memory", value(families, "memory_percent_count_average"), "7")
	expect(t, "unsupported metric", value(families, "platform_cpu_percent_count_average"), "missing")
	expect(t, "status", statusOf("platform_cpu_percent"), "unsupported not_in_metric_definitions")
	expect(t, "first requests", azure.names(), []string{"cpu_percent,memory_percent", "cpu_percent,platform_cpu_percent,memory_percent", "platform_cpu_percent"})

	healthy, all := []string{"cpu_percent,memory_percent"}, []string{"cpu_percent,memory_percent", "platform_cpu_percent"}
	for _, step := range []struct {
		later time.Duration
		want  []string
	}{
		{time.Minute, healthy}, {8 * time.Minute, healthy}, {11 * time.Minute, all}, // 10 to 20 minutes after the first refusal
		{time.Minute, healthy}, {58 * time.Minute, healthy}, {61 * time.Minute, all}, // then after 1 to 2 hours
	} {
		run.clock = run.clock.Add(step.later)
		run.scrape()
		expect(t, fmt.Sprintf("requests %s later", step.later), azure.names(), step.want)
		expect(t, "status is kept", statusOf("platform_cpu_percent"), "unsupported not_in_metric_definitions")
	}

	// The server is upgraded and has the metric now.
	azure.metrics[pgServer]["platform_cpu_percent"] = azureMetric{}
	run.clock = run.clock.Add(2 * time.Hour)
	families = run.scrape()
	expect(t, "asked again on its own", azure.names(), all)
	expect(t, "collected after the upgrade", value(families, "platform_cpu_percent_count_average"), "7")
	expect(t, "status after the upgrade", statusOf("platform_cpu_percent"), "ok")
	run.scrape()
	expect(t, "one request again", azure.names(), []string{"cpu_percent,platform_cpu_percent,memory_percent"})
}

// Azure sometimes refuses metrics it supports.
func TestMomentaryRefusalHidesNothing(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}, "mem": {}, "io": {}}}}
	refuse := false
	azure.respond = func(*url.URL) (int, string) {
		if refuse {
			return 400, `{"code":"BadRequest","message":"Failed to find metric configuration"}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "cpu", "mem", "io")}}})
	// Refused by the first collection, then for longer and longer.
	for i, refusals := range []int{1, 1, 5, int(patience / time.Minute)} {
		for ; refusals > 0; refusals-- {
			refuse = true
			expect(t, "refused", value(run.scrape(), "cpu_count_average"), "missing")
			run.clock = run.clock.Add(time.Minute)
		}
		refuse = false
		azure.names()
		for scrape := 0; scrape < 2; scrape++ {
			expect(t, fmt.Sprintf("round %d", i), value(run.scrape(), "cpu_count_average"), "7")
			expect(t, "in one request", azure.names(), []string{"cpu,mem,io"})
			run.clock = run.clock.Add(time.Minute)
		}
	}
}

// A metric that worked and is gone for good does not cost a request for ever.
// How often it is asked for until then makes no difference.
func TestMetricThatStoppedWorkingIsLeftOutLater(t *testing.T) {
	for _, interval := range []time.Duration{15 * time.Second, time.Minute, 5 * time.Minute} {
		azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}, "old": {}}}}
		run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "cpu", "old")}}})
		run.scrape()
		delete(azure.metrics[pgServer], "old")
		azure.names()
		run.scrape()
		expect(t, "found", azure.names(), []string{"cpu", "cpu,old", "old"})
		for passed := interval; passed <= patience; passed += interval {
			run.clock = run.clock.Add(interval)
			run.scrape()
			expect(t, fmt.Sprintf("kept apart after %s", passed), azure.names(), []string{"cpu", "old"})
		}
		run.scrape()
		expect(t, "left out", azure.names(), []string{"cpu"})
	}
}

// A provider may refuse everything for a while. That must not multiply the
// requests, and everything is back when it recovers.
func TestLargeRefusalStaysBounded(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{}}
	names := []string{"m0", "m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8", "m9"}
	var targets []config.Target
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("%s%d", pgServer, i)
		azure.metrics[id] = map[string]azureMetric{}
		for _, n := range names {
			azure.metrics[id][n] = azureMetric{}
		}
		targets = append(targets, config.Target{Resource: id, Metrics: metricList("Average", names...)})
	}
	refuse := false
	azure.respond = func(*url.URL) (int, string) {
		if refuse {
			return 400, `{"code":"BadRequest","message":"no"}`
		}
		return 0, ""
	}
	all := strings.TrimSuffix(strings.Repeat("7 ", 100), " ")
	run := startAzure(t, azure, config.Config{Targets: targets})
	run.scrape()
	azure.names()
	refuse = true
	for i := 0; i < 20; i++ {
		run.scrape()
		if n := len(azure.names()); n > 2*100+followUpLimit+len(names) {
			t.Fatalf("collection %d sent %d requests", i, n)
		}
		expect(t, "nothing is unaccounted for", lastStatus.get().Counts[statusError], 1000)
	}
	refuse = false
	families := run.scrape()
	expect(t, "first metric", value(families, "m0_count_average"), all)
	expect(t, "last metric", value(families, "m9_count_average"), all)
	azure.names()
	run.scrape()
	expect(t, "requests as before", len(azure.names()), 100)
}

// Metrics that are known to be refused must not keep others waiting.
func TestNewRefusalIsCheckedBeforeKnownOnes(t *testing.T) {
	limitFollowUps(t, 1)
	other := pgServer + "2"
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"x": {}, "y": {}}, other: {"healthy": {}, "z": {}}}}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{
		{Resource: pgServer, Metrics: metricList("Average", "x", "y")}, {Resource: other, Metrics: metricList("Average", "healthy", "z")},
	}})
	run.scrape()
	azure.metrics[pgServer] = map[string]azureMetric{}
	run.scrape()
	run.scrape()
	expect(t, "known to be refused", statusOf("x")+", "+statusOf("y"), "unsupported not_in_metric_definitions, unsupported not_in_metric_definitions")
	delete(azure.metrics[other], "z")
	expect(t, "refused together with z", value(run.scrape(), "healthy_count_average"), "7")
	expect(t, "waits", statusOf("x"), "error BadRequest")
}

// limitFollowUps lowers the limit, so that few resources reach it.
func limitFollowUps(t *testing.T, limit int) {
	old := followUpLimit
	t.Cleanup(func() { followUpLimit = old })
	followUpLimit = limit
}

// servers returns a target for each of n servers that have all the metrics.
func (a *azureRules) servers(n int, names ...string) (targets []config.Target) {
	a.metrics = map[string]map[string]azureMetric{}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s%d", pgServer, i)
		a.metrics[id] = map[string]azureMetric{}
		for _, name := range names {
			a.metrics[id][name] = azureMetric{}
		}
		targets = append(targets, config.Target{Resource: id, Metrics: metricList("Average", names...)})
	}
	return targets
}

func collected(families []*dto.MetricFamily, metric string) int {
	v := value(families, metric+"_count_average")
	if v == "missing" {
		return 0
	}
	return len(strings.Fields(v))
}

// Azure takes 20 metrics in a request. The 21st is in a request of its own and
// must stay out of the first one when others are taken out of that: it would
// have to wait together with metrics that are refused.
func TestMetricsDoNotMoveIntoARefusedRequest(t *testing.T) {
	limitFollowUps(t, 40)
	var names []string
	for i := 0; i < 25; i++ {
		names = append(names, fmt.Sprintf("m%02d", i))
	}
	azure := &azureRules{}
	targets := azure.servers(10, names...)
	for i := range targets { // other aggregations are counted on their own
		azure.metrics[targets[i].Resource]["other"] = azureMetric{}
		targets[i].Metrics = append(metricList("Total", "other"), targets[i].Metrics...)
	}
	for _, metrics := range azure.metrics {
		delete(metrics, "m00")
	}
	azure.respond = func(u *url.URL) (int, string) {
		if strings.Contains(u.Query().Get("metricnames"), "m01") {
			return 400, `{"code":"BadRequest","message":"m01 is defined but refused"}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: targets})
	for scrape := 0; scrape < 8; scrape++ {
		families := run.scrape()
		expect(t, fmt.Sprintf("m20 in collection %d", scrape), collected(families, "m20"), 10)
		if scrape == 7 {
			expect(t, "m19 after a few collections", collected(families, "m19"), 10)
		}
		run.clock = run.clock.Add(time.Minute)
	}
	azure.names()
	run.scrape()
	requests := strings.Join(azure.names(), " ")
	expect(t, "the first request without the refused metrics", strings.Count(requests, strings.Join(names[2:20], ",")), 10)
	expect(t, "the second request as configured", strings.Count(requests, strings.Join(names[20:], ",")), 10)
}

// What the definitions list is more likely to work than what they do not.
func TestDefinedMetricsAreCheckedFirst(t *testing.T) {
	limitFollowUps(t, 3)
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer + "1": {"cpu": {}}, pgServer + "2": {"healthy": {}, "x": {}, "y": {}}}}
	azure.respond = func(u *url.URL) (int, string) {
		if strings.Contains(u.Query().Get("metricnames"), "x") {
			return 400, `{"code":"BadRequest","message":"x is defined but refused"}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{
		{Resource: pgServer + "1", Metrics: metricList("Average", "cpu", "gone1", "gone2", "gone3")},
		{Resource: pgServer + "2", Metrics: metricList("Average", "healthy", "x", "y", "gone4")},
	}})
	expect(t, "first collection", value(run.scrape(), "healthy_count_average"), "7")
	expect(t, "waits", statusOf("gone1"), "error BadRequest")
	run.scrape()
	expect(t, "second collection", statusOf("gone1"), "unsupported not_in_metric_definitions")
}

// Azure may never accept some metrics together. They have to be split every
// time, which must not keep the other resources waiting for ever.
func TestEveryRefusedRequestGetsItsTurn(t *testing.T) {
	limitFollowUps(t, 2)
	for _, tc := range []struct {
		name  string
		total []string // metrics that are collected with another aggregation
		gone  string   // metric that is missing from the definitions
	}{
		{name: "asked one by one"},
		{name: "two refused requests", total: []string{"c", "d"}},
		{name: "accepted once split", gone: "b"},
	} {
		azure := &azureRules{}
		targets := azure.servers(5, "a", "b")
		series := []string{"a_count_average", "b_count_average"}
		for _, name := range tc.total {
			series = append(series, name+"_count_total")
		}
		for i := range targets {
			targets[i].Metrics = append(targets[i].Metrics, metricList("Total", tc.total...)...)
			for _, name := range tc.total {
				azure.metrics[targets[i].Resource][name] = azureMetric{}
			}
		}
		azure.definitions = func(resource string) (int, string) {
			listed := map[string]azureMetric{}
			for name, m := range azure.metrics[resource] {
				if name != tc.gone {
					listed[name] = m
				}
			}
			return 200, (&azureRules{metrics: map[string]map[string]azureMetric{resource: listed}}).definitionList(resource)
		}
		azure.respond = func(u *url.URL) (int, string) {
			if strings.Contains(u.Query().Get("metricnames"), ",") {
				return 400, `{"code":"BadRequest","message":"not together"}`
			}
			return 0, ""
		}
		run := startAzure(t, azure, config.Config{Targets: targets})
		turns := map[string]int{}
		for scrape := 0; scrape < 10; scrape++ {
			for _, f := range run.scrape() {
				for _, m := range f.GetMetric() {
					for _, l := range m.GetLabel() {
						if l.GetName() == "resource_name" {
							turns[f.GetName()+" "+l.GetValue()]++
						}
					}
				}
			}
			run.clock = run.clock.Add(time.Minute)
		}
		for i := range targets {
			for _, name := range series {
				if key := fmt.Sprintf("%s db%d", name, i); turns[key] < 2 {
					t.Errorf("%s: %s collected %d times", tc.name, key, turns[key])
				}
			}
		}
	}
}

// Definitions that cannot be read must not keep the others from being read.
func TestEveryDefinitionGetsItsTurn(t *testing.T) {
	limitFollowUps(t, 2)
	azure := &azureRules{}
	targets := azure.servers(5, "hourly")
	for _, target := range targets {
		azure.metrics[target.Resource]["hourly"] = azureMetric{grains: []string{"PT1H"}}
	}
	azure.respond = func(u *url.URL) (int, string) {
		if u.Query().Get("interval") == "" {
			return 200, `{"value":[{"name":{"value":"hourly"},"unit":"Count","timeseries":[]}]}`
		}
		return 0, ""
	}
	azure.definitions = func(resource string) (int, string) {
		if resource != targets[4].Resource {
			return 403, `{"error":{"code":"AuthorizationFailed","message":"no access"}}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: targets})
	for scrape, want := range []int{0, 0, 1, 1} {
		expect(t, fmt.Sprintf("collection %d", scrape), collected(run.scrape(), "hourly"), want)
		run.clock = run.clock.Add(3 * definitionErrorTTL)
	}
}

// A metric can be configured more than once for a resource.
func TestRepeatedMetricIsRefusedOnce(t *testing.T) {
	azure := &azureRules{}
	target := azure.servers(1, "cpu")[0]
	refuse := true
	azure.respond = func(*url.URL) (int, string) {
		if refuse {
			return 400, `{"code":"BadRequest","message":"Failed to find metric configuration"}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{target, target, target}})
	run.scrape()
	refuse = false
	run.clock = run.clock.Add(time.Minute)
	expect(t, "collected again at once", value(run.scrape(), "cpu_count_average"), "7")
}

// When Azure retires a metric, the definitions tell. Finding it does not take a
// request per metric then, and the other metrics of all servers are back soon.
func TestRetiredMetricDoesNotCostTheOthers(t *testing.T) {
	limitFollowUps(t, 40)
	azure := &azureRules{}
	run := startAzure(t, azure, config.Config{Targets: azure.servers(20, "a", "b", "c", "d", "e", "f", "g", "h", "i", "retired")})
	expect(t, "all servers", collected(run.scrape(), "a"), 20)
	for _, metrics := range azure.metrics {
		delete(metrics, "retired")
	}
	azure.names()
	expect(t, "in the same collection", collected(run.scrape(), "a"), 20)
	expect(t, "requests", len(azure.names()), 20+2*20)
	expect(t, "status", statusOf("retired"), "unsupported not_in_metric_definitions")
}

// The first collection does not know which metrics only have hourly values.
func TestFirstCollectionOfHourlyMetricsIsLimited(t *testing.T) {
	limitFollowUps(t, 30)
	for _, tc := range []struct {
		name    string
		metrics []string
		refused bool
	}{{"refused together", []string{"a", "b"}, true}, {"refused alone", []string{"b"}, true}, {"answered without a value", []string{"a", "b"}, false}} {
		azure := &azureRules{}
		targets := azure.servers(70, tc.metrics...)
		for _, metrics := range azure.metrics {
			for name := range metrics {
				metrics[name] = azureMetric{grains: []string{"PT1H"}}
			}
		}
		if !tc.refused {
			azure.respond = func(u *url.URL) (int, string) {
				if u.Query().Get("interval") == "" {
					return 200, `{"value":[{"name":{"value":"a"},"unit":"Count","timeseries":[]},{"name":{"value":"b"},"unit":"Count","timeseries":[]}]}`
				}
				return 0, ""
			}
		}
		run := startAzure(t, azure, config.Config{Targets: targets})
		most, more := 0, 0
		for collected(run.scrape(), "b") < 70 && more < 10 {
			most = max(most, len(azure.names())+len(azure.definitionURLs))
			azure.definitionURLs = nil
			more++
		}
		// 30 servers at a time, without a pause in between.
		if more != 2 || most != 70+30+30 {
			t.Errorf("%s: %d more collections until all are collected, at most %d requests", tc.name, more, most)
		}
		azure.names()
		run.scrape()
		expect(t, tc.name+": one request per server", len(azure.names()), 70)
	}
}

// The definitions can miss a metric that Azure does have.
func TestMetricMissingFromDefinitionsReturnsToItsGroup(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"a": {}, "b": {}, "c": {}}}}
	azure.definitions = func(string) (int, string) { return 200, `{"value":[{"name":{"value":"a"}}]}` }
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "a", "b", "c", "gone")}}})
	run.scrape()
	expect(t, "first requests", azure.names(), []string{"a", "a,b,c,gone", "b", "b,c,gone", "c", "gone"})
	run.scrape()
	expect(t, "accepted metrics share a request", azure.names(), []string{"a,b,c"})

	delete(azure.metrics[pgServer], "c")
	run.scrape()
	expect(t, "found again when it is gone", azure.names(), []string{"a", "a,b,c", "b", "b,c", "c"})
	run.scrape()
	expect(t, "and kept apart", azure.names(), []string{"a,b", "c"})
}

func TestRefusedMetricsAreNotCheckedAllAtOnce(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{}}
	var targets []config.Target
	const servers = 60
	for i := 0; i < servers; i++ {
		id := fmt.Sprintf("%s%d", pgServer, i)
		azure.metrics[id] = map[string]azureMetric{"cpu": {}}
		targets = append(targets, config.Target{Resource: id, Metrics: metricList("Average", "cpu", "u1", "u2", "u3", "u4")})
	}
	run := startAzure(t, azure, config.Config{Targets: targets})
	// The first collections share the work of finding out what is refused.
	for i, unsupported := range []int{200, 240, 240} {
		families := run.scrape()
		expect(t, fmt.Sprintf("values in collection %d", i), len(strings.Fields(value(families, "cpu_count_average"))), servers)
		expect(t, fmt.Sprintf("status in collection %d", i), fmt.Sprint(lastStatus.get().Counts[statusUnsupported], lastStatus.get().Counts[statusError]), fmt.Sprint(unsupported, 240-unsupported))
		if n := len(azure.names()); n > 3*servers+followUpLimit+5 {
			t.Errorf("collection %d sent %d requests", i, n)
		}
	}

	checked, most := 0, 0
	for minute := 0; minute < 200; minute += 2 {
		run.clock = run.clock.Add(2 * time.Minute)
		run.scrape()
		n := len(azure.names()) - servers
		checked, most = checked+n, max(most, n)
	}
	// 240 refused metrics: once within 20 minutes, then once in 1 to 2 hours.
	if checked < 2*240 || checked > 4*240 || most > 80 {
		t.Errorf("%d checks, at most %d in one collection", checked, most)
	}
}

func TestVanishedResourcesAreForgotten(t *testing.T) {
	server := func(name string) string {
		return fmt.Sprintf(`{"id":"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/%s","name":%q,"type":"Microsoft.DBforPostgreSQL/flexibleServers"}`, name, name)
	}
	azure := &azureRules{resources: []string{server("old"), server("kept")}, metrics: map[string]map[string]azureMetric{}}
	run := startAzure(t, azure, config.Config{ResourceGroups: []config.ResourceGroup{{
		ResourceGroup: "rg", ResourceTypes: []string{"Microsoft.DBforPostgreSQL/flexibleServers"}, Metrics: metricList("Average", "gone"),
	}}})
	run.scrape()
	expect(t, "both known", len(ac.support.resources), 2)
	azure.resources = azure.resources[1:]
	for hour := 0; hour < 7; hour++ {
		run.clock = run.clock.Add(time.Hour)
		run.scrape()
	}
	expect(t, "the collected one is left", len(ac.support.resources), 1)
}

func TestMetricWithoutOneMinuteValuesUsesItsOwnGrain(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{fileService: {
		"Transactions": {grains: []string{"PT1M", "PT1H"}},
		"FileCapacity": {grains: []string{"PT1H", "PT6H", "P1D"}, points: `{"timeStamp":"a","average":40},{"timeStamp":"b","average":50},{"timeStamp":"c"}`},
		"FileCount":    {grains: []string{"PT1H"}},
	}}}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{
		Resource: fileService, Metrics: metricList("Average", "Transactions", "FileCapacity", "FileCount"),
	}}})

	families := run.scrape()
	expect(t, "one-minute metric", value(families, "transactions_count_average"), "7")
	expect(t, "last hour with a value", value(families, "filecapacity_count_average"), "50")
	expect(t, "status", statusOf("FileCapacity"), "ok")
	azure.names()

	run.scrape()
	azure.mu.Lock()
	for _, u := range azure.requests {
		if u.Query().Get("interval") != "PT1H" {
			continue
		}
		from, to, _ := strings.Cut(u.Query().Get("timespan"), "/")
		a, _ := time.Parse(time.RFC3339, from)
		b, _ := time.Parse(time.RFC3339, to)
		expect(t, "time range", b.Sub(a), 6*time.Hour)
	}
	azure.mu.Unlock()
	expect(t, "one request per grain", azure.names(), []string{"FileCapacity,FileCount@PT1H", "Transactions"})
}

// A metric without one-minute values can also be refused on its own, or be
// answered without data.
func TestHourlyMetricIsRecognizedFromItsDefinition(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{
		fileService: {"FileCapacity": {grains: []string{"PT1H"}}},
		pgServer:    {"backup": {grains: []string{"PT15M", "PT1H"}}},
	}}
	azure.respond = func(u *url.URL) (int, string) {
		if u.Query().Get("metricnames") == "backup" && u.Query().Get("interval") == "" {
			return 200, `{"value":[{"name":{"value":"backup"},"unit":"Count","timeseries":[]}]}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{
		{Resource: fileService, Metrics: metricList("Average", "FileCapacity")}, {Resource: pgServer, Metrics: metricList("Average", "backup")},
	}})
	families := run.scrape()
	expect(t, "refused", value(families, "filecapacity_count_average"), "7")
	expect(t, "answered without data", value(families, "backup_count_average"), "7")
	expect(t, "requests", azure.names(), []string{"FileCapacity", "FileCapacity@PT1H", "backup", "backup@PT15M"})
	run.scrape()
	expect(t, "later requests", azure.names(), []string{"FileCapacity@PT1H", "backup@PT15M"})
}

// Azure may also answer with a time stamp only. An hourly metric must not be
// exported as 0 then.
func TestHourlyMetricIsNeverExportedAsZero(t *testing.T) {
	for hourly, want := range map[string]string{`{"timeStamp":"a","average":50}`: "50", `{"timeStamp":"a"}`: "missing"} {
		azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cap": {grains: []string{"PT1H"}, points: hourly}}}}
		azure.respond = func(u *url.URL) (int, string) {
			if u.Query().Get("interval") == "" {
				return 200, `{"value":[{"name":{"value":"cap"},"unit":"Count","timeseries":[{"data":[{"timeStamp":"t"}]}]}]}`
			}
			return 0, ""
		}
		run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "cap")}}})
		for scrape := 0; scrape < 2; scrape++ {
			expect(t, fmt.Sprintf("%s scrape %d", hourly, scrape), value(run.scrape(), "cap_count_average"), want)
		}
	}
}

func TestUnreadableResponseDoesNotCostTheOthers(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}, "bad": {}}}}
	azure.respond = func(u *url.URL) (int, string) {
		if u.Query().Get("aggregation") == "Total" {
			return 200, `{"value":[{"name":{"value":"bad"},"timeseries":[{"data":[{"total":"NaN"}]}]}]}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: append(metricList("Average", "cpu"), metricList("Total", "bad")...)}}})
	expect(t, "other request", value(run.scrape(), "cpu_count_average"), "7")
	expect(t, "status", statusOf("bad"), "error unreadable_response")
}

func TestNoDataIsToldApartFromZero(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {
		"zero":   {points: `{"timeStamp":"t","average":0}`},
		"silent": {points: `{"timeStamp":"t"}`},
		"counts": {points: `{"timeStamp":"t"}`, aggregations: []string{"Total"}},
	}}}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "zero", "silent", "counts")}}})
	families := run.scrape()
	expect(t, "zero", statusOf("zero"), "ok")
	expect(t, "silent", statusOf("silent"), "no_data no_value")
	expect(t, "wrong aggregation", statusOf("counts"), "no_data aggregation_not_supported")
	expect(t, "value without data stays 0 as before", value(families, "silent_count_average"), "0")
	for _, step := range []struct {
		later time.Duration
		reads int
	}{{0, 1}, {6*time.Hour - time.Minute, 1}, {6 * time.Hour, 2}} { // kept for 6 to 12 hours
		run.clock = run.clock.Add(step.later)
		run.scrape()
		expect(t, fmt.Sprintf("definitions read, %s later", step.later), len(azure.definitionURLs), step.reads)
	}
}

func TestStatusMetrics(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}, "silent": {points: `{"timeStamp":"t"}`}}}}
	target := config.Target{Resource: pgServer, Metrics: metricList("Average", "cpu", "silent", "gone")}
	for _, tc := range []struct{ mode, summary, detail string }{
		{"", "0 1 1 1", "missing"},
		{config.CollectionStatusSummary, "0 1 1 1", "missing"},
		// The entry is configured twice, the repeated series must not fail the scrape.
		{config.CollectionStatusDetail, "0 2 2 2", "1 1"},
		{config.CollectionStatusNone, "missing", "missing"},
	} {
		t.Run("mode "+tc.mode, func(t *testing.T) {
			targets := []config.Target{target}
			if tc.mode == config.CollectionStatusDetail {
				targets = append(targets, target)
			}
			families := startAzure(t, azure, config.Config{CollectionStatus: tc.mode, Targets: targets}).scrape()
			expect(t, "summary", value(families, "azure_exporter_configured_metrics"), tc.summary)
			expect(t, "detail", value(families, "azure_exporter_metric_not_collected"), tc.detail)
		})
	}
}

func TestResourceGroupCollectsStorageServices(t *testing.T) {
	account := func(name, kind string) string {
		return fmt.Sprintf(`{"id":"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/%s","name":%q,"type":"Microsoft.Storage/storageAccounts","kind":%q,"location":"koreacentral","tags":{"team":"a"}}`, name, name, kind)
	}
	azure := &azureRules{
		metrics:   map[string]map[string]azureMetric{fileService: {"Transactions": {}}},
		resources: []string{account("files", "StorageV2"), account("blobs", "BlockBlobStorage"), account("skipped", "StorageV2")},
	}
	run := startAzure(t, azure, config.Config{ResourceGroups: []config.ResourceGroup{{
		ResourceGroup: "rg", ResourceTypes: []string{"microsoft.storage/storageaccounts/fileservices"}, Metrics: metricList("Total", "Transactions"),
		ResourceNameExcludeRe: []config.Regexp{mustRegexp(t, "skip.*")},
	}}})
	families := run.scrape()
	expect(t, "asks for the storage accounts", azure.listFilters, []string{"resourcetype eq 'Microsoft.Storage/storageAccounts'"})
	expect(t, "requests", len(azure.requests), 1)
	expect(t, "path", azure.requests[0].Path, "/subscriptions/sub"+fileService+"/providers/microsoft.insights/metrics")
	expect(t, "value", value(families, "transactions_count_total"), "7")
	for name, want := range map[string]string{
		"transactions_count_total": "resource_group=rg,resource_name=files,resource_type=Microsoft.Storage/storageAccounts/fileServices,sub_resource_name=default",
		"azure_resource_info":      "tag_team=a",
	} {
		for labels := range seriesByLabels(t, families, name) {
			if !strings.Contains(labels, want) {
				t.Errorf("%s labels = %s, want %s", name, labels, want)
			}
		}
	}
}

// Tagged resources are selected by the exact spelling of their type, and the
// lookup may return any form of kind and sku.
func TestTaggedResourcesOfEverySpelling(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{}}
	for name, typ := range map[string]string{"a": "Microsoft.Web/serverFarms", "b": "Microsoft.Web/serverfarms"} {
		id := "/resourceGroups/rg/providers/" + typ + "/" + name
		azure.metrics[id] = map[string]azureMetric{"m": {}}
		azure.resources = append(azure.resources, fmt.Sprintf(`{"id":"/subscriptions/sub%s","name":%q,"type":%q,"kind":{"x":1},"sku":"Premium"}`, id, name, typ))
	}
	run := startAzure(t, azure, config.Config{ResourceTags: []config.ResourceTag{{
		ResourceTagName: "k", ResourceTagValue: "v", ResourceTypes: []string{"Microsoft.Web/serverFarms", "Microsoft.Web/serverfarms", "Microsoft.Web/serverfarms"}, Metrics: metricList("Average", "m"),
	}}})
	ac.APIVersions = APIVersionMap{"Microsoft.Web/serverFarms": "2024-01-01"}
	expect(t, "values", value(run.scrape(), "m_count_average"), "7 7")
}

func TestExpandStorageServicesKeepsOtherResources(t *testing.T) {
	text := func(s string) json.RawMessage { return json.RawMessage(`"` + s + `"`) }
	resources := []AzureResource{
		{ID: "/vm", Type: "Microsoft.Compute/virtualMachines"},
		{ID: "/sa", Type: "Microsoft.Storage/storageAccounts", Kind: text("StorageV2"), Sku: json.RawMessage(`{"name":"Standard_LRS","tier":"Standard"}`)},
		{ID: "/fs", Type: "Microsoft.Storage/storageAccounts", Kind: text("FileStorage"), Sku: json.RawMessage(`{"name":"Premium_LRS","tier":"Premium"}`)},
		{ID: "/pb", Type: "Microsoft.Storage/storageAccounts", Kind: text("StorageV2"), Sku: json.RawMessage(`{"name":"Premium_LRS","tier":"Premium"}`)},
	}
	ids := func(types ...string) string {
		var out []string
		for _, r := range expandStorageServices(resources, types) {
			out = append(out, r.ID)
		}
		return strings.Join(out, " ")
	}
	service := "Microsoft.Storage/storageAccounts/"
	expect(t, "no services", ids("Microsoft.Compute/virtualMachines", "Microsoft.Storage/storageAccounts"), "/vm /sa /fs /pb")
	expect(t, "services only", ids("Microsoft.Compute/virtualMachines", service+"blobServices", service+"fileServices"),
		"/vm /sa/blobServices/default /sa/fileServices/default /fs/fileServices/default /pb/blobServices/default")
	expect(t, "account and service", ids("microsoft.storage/storageaccounts", service+"queueServices"), "/vm /sa /sa/queueServices/default /fs /pb")
	expect(t, "types to list", listedTypes([]string{service + "fileServices", "A/b", service + "blobServices"}), []string{"Microsoft.Storage/storageAccounts", "A/b"})
}

func TestEntryWithoutResourcesIsLoggedOnce(t *testing.T) {
	logs := captureDiagnosticLogs(t)
	run := startAzure(t, &azureRules{}, config.Config{ResourceGroups: []config.ResourceGroup{{
		ResourceGroup: "empty", ResourceTypes: []string{"Microsoft.Cache/redis"}, Metrics: metricList("Total", "m"),
	}}})
	run.scrape()
	run.scrape()
	expect(t, "log lines", strings.Count(logs.String(), "No resources found for resource_group=empty resource_types=Microsoft.Cache/redis"), 1)
	expect(t, "report", len(lastStatus.get().Empty), 1)
}

func TestUnreadableDefinitionsAreRetried(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}}}}
	azure.definitions = func(string) (int, string) {
		return 403, `{"error":{"code":"AuthorizationFailed","message":"no access"}}`
	}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "cpu", "gone")}}})
	families := run.scrape()
	expect(t, "healthy metric", value(families, "cpu_count_average"), "7")
	expect(t, "Azure's own code", statusOf("gone"), "error BadRequest")
	azure.names()

	// Without definitions it may be a metric Azure supports.
	run.scrape()
	expect(t, "asked again at once", azure.names(), []string{"cpu", "gone"})
	run.scrape()
	expect(t, "left out after the second refusal", azure.names(), []string{"cpu"})
	expect(t, "definitions are not asked for again", len(azure.definitionURLs), 1)
	azure.definitions = nil
	run.clock = run.clock.Add(2 * definitionErrorTTL)
	run.scrape()
	expect(t, "explained later", statusOf("gone"), "unsupported not_in_metric_definitions")
}

func TestRejectedForAnotherReasonIsAskedOneByOne(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"a": {}, "b": {}, "c": {}}}}
	azure.respond = func(u *url.URL) (int, string) {
		if strings.Contains(u.Query().Get("metricnames"), "b") {
			return 400, `{"code":"BadRequest","message":"b is defined but refused"}`
		}
		return 0, ""
	}
	logs := captureDiagnosticLogs(t)
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "a", "b", "c")}}})
	for _, requests := range [][]string{{"a", "a,b,c", "b", "c"}, {"a,c", "b"}} {
		families := run.scrape()
		expect(t, "requests", azure.names(), requests)
		expect(t, "others are collected", value(families, "a_count_average")+value(families, "c_count_average"), "77")
		expect(t, "status", statusOf("b"), "error BadRequest")
	}
	expect(t, "refused request in the log", strings.Count(logs.String(), "Received 400 status for resource "+pgServer+" metrics=a,b,c "), 1)
	// Left out for 2 to 4 minutes, 5 to 10, 10 to 20, 20 to 40, and then 1 to 2 hours.
	for _, step := range []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, time.Hour, time.Hour} {
		run.clock = run.clock.Add(step - time.Minute)
		run.scrape()
		expect(t, fmt.Sprintf("within %s", step), azure.names(), []string{"a,c"})
		run.clock = run.clock.Add(step + time.Minute)
		run.scrape()
		expect(t, fmt.Sprintf("after %s", 2*step), azure.names(), []string{"a,c", "b"})
	}
}

func TestDefinitionsThatTellNothing(t *testing.T) {
	for definitions, want := range map[string]string{
		`{"value":[]}`: "unsupported not_in_metric_definitions", // the resource has no metrics
		`{}`:           "error BadRequest", `null`: "error BadRequest", `"text"`: "error BadRequest",
	} {
		azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {}}}
		azure.definitions = func(string) (int, string) { return 200, definitions }
		run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "gone")}}})
		run.scrape()
		expect(t, definitions, statusOf("gone"), want)
	}
}

func TestThrottledRequestIsAskedAgain(t *testing.T) {
	throttled := true
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}, "mem": {}}}}
	azure.respond = func(*url.URL) (int, string) {
		if throttled {
			return 429, `{"code":"TooManyRequests","message":"slow down"}`
		}
		return 0, ""
	}
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "cpu", "mem")}}})
	run.scrape()
	expect(t, "status", statusOf("cpu"), "error TooManyRequests")
	expect(t, "no extra requests while throttled", azure.names(), []string{"cpu,mem"})
	expect(t, "no definitions either", len(azure.definitionURLs), 0)
	throttled = false
	expect(t, "next collection", value(run.scrape(), "cpu_count_average"), "7")
}

func TestStatusAndConfigPages(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}}}}
	startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "cpu", "gone")}}})
	get := func(h http.HandlerFunc, target string) (int, string) {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest("GET", target, nil))
		return w.Code, w.Body.String()
	}
	if code, _ := get(statusHandler, "/status"); code != http.StatusServiceUnavailable {
		t.Errorf("status before the first collection = %d", code)
	}
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest("GET", "/metrics", nil))
	expect(t, "pages header", w.Header().Get("X-Whatap-Exporter-Pages"), "/config,/status")
	_, text := get(statusHandler, "/status")
	for _, want := range []string{"configured metrics: 2, ok 1, no_data 0, unsupported 1, error 0", "gone", "not_in_metric_definitions", "Failed to find metric configuration for metric: gone"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in status page:\n%s", want, text)
		}
	}
	_, raw := get(statusHandler, "/status?format=json")
	var report collectionReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil || report.Total != 2 || report.Counts[statusUnsupported] != 1 {
		t.Errorf("json report %v: %s", err, raw)
	}
	_, shown := get(configHandler, "/config")
	if !strings.Contains(shown, "client_secret: (set)") || !strings.Contains(shown, "- name: gone") {
		t.Errorf("config page:\n%s", shown)
	}
	for _, secret := range []string{"hidden-secret", "tenant_id: tenant", "client_id: client", "subscription_id: sub"} {
		if strings.Contains(shown, secret) {
			t.Errorf("config page shows %q", secret)
		}
	}
}

func TestPagesHideIdentifiers(t *testing.T) {
	startAzure(t, &azureRules{}, config.Config{ResourceTags: []config.ResourceTag{{
		ResourceTagName: "a", ResourceTagValue: "b", Metrics: metricList("Total", "m"), XXX: map[string]interface{}{"client_secret": "misplaced"},
	}}})
	sc.C.Credentials = config.Credentials{SubscriptionID: "SUBSCRIPTION-ID", TenantID: "TENANT-ID", ClientID: "CLIENT-ID", ClientSecret: "hidden-secret"}
	report := newCollectionReport()
	message := "client CLIENT-ID of TENANT-ID may not read /subscriptions/SUBSCRIPTION-ID"
	report.fail(fmt.Errorf("%s", message))
	report.record(resourceMeta{resourceID: pgServer}, "cpu", metricOutcome{status: statusError, reason: "AuthorizationFailed", message: message})
	lastStatus.set(report)
	for target, h := range map[string]http.HandlerFunc{"/status": statusHandler, "/status?format=json": statusHandler, "/config": configHandler} {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest("GET", target, nil))
		for _, id := range []string{"SUBSCRIPTION-ID", "TENANT-ID", "CLIENT-ID", "hidden-secret", "misplaced"} {
			if strings.Contains(w.Body.String(), id) {
				t.Errorf("%s shows %s:\n%s", target, id, w.Body.String())
			}
		}
		if target != "/config" && strings.Count(w.Body.String(), "client (hidden) of (hidden) may not read /subscriptions/(hidden)") != 2 {
			t.Errorf("%s:\n%s", target, w.Body.String())
		}
	}
	if len(sc.C.ResourceTags[0].XXX) != 1 {
		t.Error("the page changed the configuration")
	}
}

// Azure allows brackets and Hangul in the name of a resource group.
func TestStatusMetricHasTheResourceLabelsOfTheValues(t *testing.T) {
	id := "/resourceGroups/rg(운영)/providers/Microsoft.Storage/storageAccounts/files/fileServices/default"
	azure := &azureRules{metrics: map[string]map[string]azureMetric{id: {"cpu": {}}}}
	run := startAzure(t, azure, config.Config{CollectionStatus: "detail", Targets: []config.Target{{Resource: id, Metrics: metricList("Average", "cpu", "gone")}}})
	families := run.scrape()
	for values := range seriesByLabels(t, families, "cpu_count_average") {
		for status := range seriesByLabels(t, families, "azure_exporter_metric_not_collected") {
			for _, label := range strings.Split(values, ",") {
				if !strings.Contains(status, label) {
					t.Errorf("%s is missing in %s", label, status)
				}
			}
		}
	}
	expect(t, "readable on the page", lastStatus.get().Metrics[0].ResourceGroup, "rg(운영)")
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedIdentityFailureIsAnError(t *testing.T) {
	startAzure(t, &azureRules{}, config.Config{})
	sc.C.Credentials.ClientID = ""
	ac.client = &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("no route to host") })}
	if err := ac.getAccessToken(); err == nil || !strings.Contains(err.Error(), "no route to host") {
		t.Errorf("err = %v", err)
	}
}

// Two agents may scrape the exporter while its token is about to expire.
func TestScrapesAtTheSameTime(t *testing.T) {
	azure := &azureRules{metrics: map[string]map[string]azureMetric{pgServer: {"cpu": {}, "cap": {grains: []string{"PT1H"}}}}}
	startAzure(t, azure, config.Config{CollectionStatus: "detail", Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "cpu", "cap", "gone")}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"access_token":"t","expires_on":"%d"}`, time.Now().Add(9*time.Minute).Unix())
	}))
	defer srv.Close()
	sc.C.ActiveDirectoryAuthorityURL = srv.URL
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 10; k++ {
				w := httptest.NewRecorder()
				handler(w, httptest.NewRequest("GET", "/metrics", nil))
				if !strings.Contains(w.Body.String(), "cpu_count_average{") || !strings.Contains(w.Body.String(), "cap_count_average{") {
					t.Errorf("HTTP %d: %s", w.Code, w.Body.String())
				}
				statusHandler(httptest.NewRecorder(), httptest.NewRequest("GET", "/status", nil))
				configHandler(httptest.NewRecorder(), httptest.NewRequest("GET", "/config", nil))
			}
		}()
	}
	wg.Wait()
}

func TestCoarseGrain(t *testing.T) {
	for grains, want := range map[string]string{
		"": "", "PT1M PT5M PT1H": "", "PT1H PT1M": "", "P1D PT1H PT6H": "PT1H", "PT5M PT1H": "PT5M", "pt1h": "PT1H", "PT7M": "",
	} {
		expect(t, grains, coarseGrain(strings.Fields(grains)), want)
	}
}
