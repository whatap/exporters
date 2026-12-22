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

	for _, later := range []time.Duration{time.Minute, rejectionTTL - 2*time.Minute} {
		run.clock = run.clock.Add(later)
		run.scrape()
		expect(t, "later requests leave it out", azure.names(), []string{"cpu_percent,memory_percent"})
	}
	expect(t, "status is kept", statusOf("platform_cpu_percent"), "unsupported not_in_metric_definitions")

	// The server is upgraded and has the metric now.
	azure.metrics[pgServer]["platform_cpu_percent"] = azureMetric{}
	run.clock = run.clock.Add(rejectionTTL)
	families = run.scrape()
	expect(t, "asked again on its own", azure.names(), []string{"cpu_percent,memory_percent", "platform_cpu_percent"})
	expect(t, "collected after the upgrade", value(families, "platform_cpu_percent_count_average"), "7")
	expect(t, "status after the upgrade", statusOf("platform_cpu_percent"), "ok")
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
	run.scrape()
	expect(t, "definitions are read once", len(azure.definitionURLs), 1)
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

func TestExpandStorageServicesKeepsOtherResources(t *testing.T) {
	resources := []AzureResource{
		{ID: "/vm", Type: "Microsoft.Compute/virtualMachines"},
		{ID: "/sa", Type: "Microsoft.Storage/storageAccounts", Kind: "StorageV2"},
		{ID: "/fs", Type: "Microsoft.Storage/storageAccounts", Kind: "FileStorage"},
	}
	ids := func(types ...string) string {
		var out []string
		for _, r := range expandStorageServices(resources, types) {
			out = append(out, r.ID)
		}
		return strings.Join(out, " ")
	}
	service := "Microsoft.Storage/storageAccounts/"
	expect(t, "no services", ids("Microsoft.Compute/virtualMachines", "Microsoft.Storage/storageAccounts"), "/vm /sa /fs")
	expect(t, "services only", ids("Microsoft.Compute/virtualMachines", service+"blobServices", service+"fileServices"),
		"/vm /sa/blobServices/default /sa/fileServices/default /fs/fileServices/default")
	expect(t, "account and service", ids("microsoft.storage/storageaccounts", service+"queueServices"), "/vm /sa /sa/queueServices/default /fs")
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

	run.scrape()
	expect(t, "left out meanwhile", azure.names(), []string{"cpu"})
	azure.definitions = nil
	run.clock = run.clock.Add(definitionErrorTTL)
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
	run := startAzure(t, azure, config.Config{Targets: []config.Target{{Resource: pgServer, Metrics: metricList("Average", "a", "b", "c")}}})
	families := run.scrape()
	expect(t, "requests", azure.names(), []string{"a", "a,b,c", "b", "c"})
	expect(t, "others are collected", value(families, "a_count_average")+value(families, "c_count_average"), "77")
	expect(t, "status", statusOf("b"), "error BadRequest")
	run.scrape()
	expect(t, "left out afterwards", azure.names(), []string{"a,c"})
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
