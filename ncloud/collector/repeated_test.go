package collector

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/whatap/ncloud_exporter/config"
	"github.com/whatap/ncloud_exporter/ncloud"
)

// A fake NCP that repeats each load balancer metric per listener and refuses
// requests that come faster than ten a second, like the real one did.
func TestRepeatedDefinitionsAndThrottling(t *testing.T) {
	var last time.Time
	refused, queries := 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/cw_fea/real/cw/api/schema/system/list", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"cw_key":"1","prodName":"Load Balancer Monitor(VPC)"}]`))
	})
	mux.HandleFunc("/vloadbalancer/v2/getLoadBalancerInstanceList", func(w http.ResponseWriter, r *http.Request) {
		var l []string
		for _, id := range strings.Fields("a b c d e f g h i j k l m n o p q r s t") {
			l = append(l, `{"loadBalancerInstanceNo":"`+id+`","loadBalancerName":"lb-`+id+`"}`)
		}
		w.Write([]byte(`{"getLoadBalancerInstanceListResponse":{"loadBalancerInstanceList":[` + strings.Join(l, ",") + `]}}`))
	})
	mux.HandleFunc("/cw_fea/real/cw/api/rule/group/metric/search", func(w http.ResponseWriter, r *http.Request) {
		var l []string
		for listener := 0; listener < 52; listener++ {
			for _, m := range []string{"m1", "m2", "m3", "m4"} {
				l = append(l, `{"metric":"`+m+`","idDimension":"instanceId","options":{"Min1":["AVG"]}}`)
			}
		}
		w.Write([]byte(`{"metrics":[` + strings.Join(l, ",") + `]}`))
	})
	mux.HandleFunc("/cw_fea/real/cw/api/data/query/multiple", func(w http.ResponseWriter, r *http.Request) {
		if time.Since(last) < 100*time.Millisecond || queries == 1 && refused == 0 {
			refused++
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		last = time.Now()
		queries++
		var req ncloud.QueryDataMultiRequest
		json.NewDecoder(r.Body).Decode(&req)
		var out []ncloud.MetricListResponseItem
		for _, q := range req.MetricInfoList {
			out = append(out, ncloud.MetricListResponseItem{MetricName: q.MetricName, Dimensions: q.Dimensions, Dps: [][]interface{}{{1, 2}}})
		}
		json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	t.Setenv("NCLOUD_CW_API_GW", srv.URL)
	t.Setenv("NCLOUD_API_GW", srv.URL)

	cl := ncloud.NewClient("a", "b")
	cl.Backoff = 10 * time.Millisecond
	c := NewNCloudCollector(ncloud.NewCloudInsightClient(cl), ncloud.NewResourceClient(cl), &config.Config{Namespaces: []config.NamespaceConfig{{Name: "ncloud.vloadbalancer", Enabled: true, Regions: []string{"KR"}, Interval: "Min1", Aggregations: []string{"AVG"}}}})
	if err := c.InitCWKeys(); err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	for scrape := 0; scrape < 2; scrape++ {
		queries = 0
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		series := 0
		for _, f := range families {
			switch {
			case strings.HasPrefix(f.GetName(), "ncloud_vloadbalancer_"):
				series += len(f.Metric)
			case f.GetName() == "ncloud_scrape_errors_total" && f.Metric[0].GetGauge().GetValue() != 0:
				t.Error("scrape errors")
			}
		}
		if series != 80 || queries != 4 {
			t.Errorf("scrape %d: %d series, %d queries, want 80 and 4", scrape, series, queries)
		}
	}
	if refused != 1 {
		t.Errorf("%d requests refused, want only the forced one", refused)
	}
}

// NCP may leave a server out of a batch answer. Its neighbours must not inherit
// each other's values.
func TestOmittedAnswerDoesNotShiftValues(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/cw_fea/real/cw/api/schema/system/list", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"cw_key":"1","prodName":"Load Balancer Monitor(VPC)"}]`))
	})
	mux.HandleFunc("/vloadbalancer/v2/getLoadBalancerInstanceList", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"getLoadBalancerInstanceListResponse":{"loadBalancerInstanceList":[{"loadBalancerInstanceNo":"1"},{"loadBalancerInstanceNo":"2"},{"loadBalancerInstanceNo":"3"}]}}`))
	})
	mux.HandleFunc("/cw_fea/real/cw/api/rule/group/metric/search", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metrics":[{"metric":"m1","idDimension":"instanceId","options":{"Min1":["AVG"]}}]}`))
	})
	mux.HandleFunc("/cw_fea/real/cw/api/data/query/multiple", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"metric":"m1","aggregation":"AVG","dimensions":{"instanceId":"1"},"dps":[[1,10]]},{"metric":"m1","aggregation":"AVG","dimensions":{"instanceId":"3"},"dps":[[1,30]]}]`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	t.Setenv("NCLOUD_CW_API_GW", srv.URL)
	t.Setenv("NCLOUD_API_GW", srv.URL)

	cl := ncloud.NewClient("a", "b")
	c := NewNCloudCollector(ncloud.NewCloudInsightClient(cl), ncloud.NewResourceClient(cl), &config.Config{Namespaces: []config.NamespaceConfig{{Name: "ncloud.vloadbalancer", Enabled: true, Regions: []string{"KR"}, Interval: "Min1", Aggregations: []string{"AVG"}}}})
	if err := c.InitCWKeys(); err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range families {
		if !strings.HasPrefix(f.GetName(), "ncloud_vloadbalancer_") {
			continue
		}
		for _, m := range f.Metric {
			for _, l := range m.Label {
				if strings.Contains(strings.ToLower(l.GetName()), "instanceno") {
					got[l.GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
	}
	if len(got) != 2 || got["1"] != 10 || got["3"] != 30 {
		t.Errorf("values by load balancer = %v, want 1:10 and 3:30", got)
	}
}
