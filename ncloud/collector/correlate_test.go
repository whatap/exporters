package collector

import (
	"testing"

	"github.com/whatap/ncloud_exporter/ncloud"
)

func query(metric, id, aggr string) ncloud.MetricInfo {
	return ncloud.MetricInfo{MetricName: metric, Aggregation: aggr, Dimensions: map[string]string{"instanceNo": id}}
}

func answer(metric, id, aggr string) ncloud.MetricListResponseItem {
	return ncloud.MetricListResponseItem{MetricName: metric, Aggregation: aggr, Dimensions: map[string]string{"instanceNo": id}}
}

func TestMatchQuery(t *testing.T) {
	batch := []ncloud.MetricInfo{query("cpu", "1", "AVG"), query("cpu", "2", "AVG"), query("cpu", "3", "AVG"), query("cpu", "3", "MAX")}

	tests := []struct {
		name string
		pos  int
		item ncloud.MetricListResponseItem
		want int
	}{
		{"same position", 1, answer("cpu", "2", "AVG"), 1},
		{"an earlier answer was omitted", 1, answer("cpu", "3", "AVG"), 2},
		{"aggregation tells two queries apart", 0, answer("cpu", "3", "MAX"), 3},
		{"position past the batch", 9, answer("cpu", "1", "AVG"), 0},
		{"answer for a resource nobody asked for", 0, answer("cpu", "4", "AVG"), -1},
		{"answer for another metric", 0, answer("mem", "1", "AVG"), -1},
		{"no aggregation in the answer, two candidates", 0, answer("cpu", "3", ""), -1},
		{"no identity in the answer keeps the position", 2, ncloud.MetricListResponseItem{}, 2},
		{"extra dimensions in the answer are ignored", 0, ncloud.MetricListResponseItem{MetricName: "cpu", Aggregation: "AVG", Dimensions: map[string]string{"instanceNo": "1", "type": "svr"}}, 0},
		{"aggregation case is ignored", 0, answer("cpu", "1", "avg"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchQuery(batch, tt.pos, tt.item); got != tt.want {
				t.Errorf("matchQuery() = %d, want %d", got, tt.want)
			}
		})
	}
}
