package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/whatap/oci_metrics_exporter/model"
)

const (
	testTenancy     = "ocid1.tenancy.oc1..exampleuniqueid"
	testUser        = "ocid1.user.oc1..exampleuniqueid"
	testCompartment = "ocid1.compartment.oc1..exampleuniqueid"
	testFingerprint = "12:34:56:78:90:ab:cd:ef:12:34:56:78:90:ab:cd:ef"
	testKeyFile     = "/etc/oci_metrics_exporter/oci_api_key.pem"
)

const base = `listen_address: 127.0.0.1:9108
auth:
  tenancy_ocid: ocid1.tenancy.oc1..exampleuniqueid
  user_ocid: ocid1.user.oc1..exampleuniqueid
  fingerprint: "12:34:56:78:90:ab:cd:ef:12:34:56:78:90:ab:cd:ef"
  private_key_file: /etc/oci_metrics_exporter/oci_api_key.pem
collection:
  interval: 5m
  delay: 3m
  timeout: 2m
  max_requests_per_second: 5
targets:
  - regions: [ap-seoul-1]
    compartment_ocid: ocid1.compartment.oc1..exampleuniqueid
    compartment_in_subtree: false
    namespace: oci_computeagent
    resource_group: ""
    metrics:
      - name: CpuUtilization
        statistics: [mean, max]
`

// Text that must never show up in an error message. Rejected OCIDs in the
// tests carry "secretid" so one list covers them all.
var forbidden = []string{
	"exampleuniqueid", "secretid", "12:34:56", "AB:CD", "oci_api_key", "relative/key",
}

// edit returns base with each old text replaced by the new one. Every old
// text must occur exactly once so a case cannot silently test nothing.
func edit(pairs ...string) string {
	out := base
	for i := 0; i < len(pairs); i += 2 {
		if strings.Count(out, pairs[i]) != 1 {
			panic("edit: text not found exactly once: " + pairs[i])
		}
		out = strings.Replace(out, pairs[i], pairs[i+1], 1)
	}
	return out
}

func checkNoSecrets(t *testing.T, err error) {
	t.Helper()
	for _, s := range forbidden {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error text contains %q: %v", s, err)
		}
	}
}

func TestBaseIsValid(t *testing.T) {
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("Parse(base): %v", err)
	}
	want := Auth{TenancyOCID: testTenancy, UserOCID: testUser, Fingerprint: testFingerprint, PrivateKeyFile: testKeyFile}
	if c.Auth != want {
		t.Errorf("Auth = %+v, want %+v", c.Auth, want)
	}
}

func TestValidation(t *testing.T) {
	const (
		stat0 = "targets[0].metrics[0].statistics[0]"
		stat1 = "targets[0].metrics[0].statistics[1]"
		comp  = "targets[0].compartment_ocid"
	)
	cases := []struct {
		name    string
		yaml    string
		wantErr string // empty: accepted; otherwise the error names this path
	}{
		{"interval 1m", edit("interval: 5m", "interval: 1m"), ""},
		{"interval 1h", edit("interval: 5m", "interval: 1h"), ""},
		{"interval 2m", edit("interval: 5m", "interval: 2m"), "collection.interval"},
		{"interval 0", edit("interval: 5m", "interval: 0"), "collection.interval"},
		{"interval no unit", edit("interval: 5m", "interval: 300"), "collection.interval"},
		{"interval text", edit("interval: 5m", "interval: often"), "collection.interval"},

		{"delay 0", edit("delay: 3m", "delay: 0s"), ""},
		{"delay 30m", edit("delay: 3m", "delay: 30m"), ""},
		{"delay over", edit("delay: 3m", "delay: 30m1s"), "collection.delay"},
		{"delay negative", edit("delay: 3m", "delay: -1s"), "collection.delay"},

		{"timeout 10s", edit("timeout: 2m", "timeout: 10s"), ""},
		{"timeout 10m", edit("timeout: 2m", "timeout: 10m"), ""},
		{"timeout under", edit("timeout: 2m", "timeout: 9s"), "collection.timeout"},
		{"timeout over", edit("timeout: 2m", "timeout: 10m1s"), "collection.timeout"},

		{"rate 10", edit("max_requests_per_second: 5", "max_requests_per_second: 10"), ""},
		{"rate 0.5", edit("max_requests_per_second: 5", "max_requests_per_second: 0.5"), ""},
		{"rate 0", edit("max_requests_per_second: 5", "max_requests_per_second: 0"), "collection.max_requests_per_second"},
		{"rate overflow", edit("max_requests_per_second: 5", "max_requests_per_second: 1.0e-15"), "collection.max_requests_per_second"},
		{"rate negative", edit("max_requests_per_second: 5", "max_requests_per_second: -1"), "collection.max_requests_per_second"},
		{"rate over", edit("max_requests_per_second: 5", "max_requests_per_second: 10.5"), "collection.max_requests_per_second"},
		{"rate nan", edit("max_requests_per_second: 5", "max_requests_per_second: .nan"), "collection.max_requests_per_second"},

		{"listen all interfaces", edit("listen_address: 127.0.0.1:9108", `listen_address: ":9108"`), ""},
		{"listen ipv6", edit("listen_address: 127.0.0.1:9108", `listen_address: "[::1]:65535"`), ""},
		{"listen no port", edit("listen_address: 127.0.0.1:9108", "listen_address: 127.0.0.1"), "listen_address"},
		{"listen port 0", edit("listen_address: 127.0.0.1:9108", "listen_address: 127.0.0.1:0"), "listen_address"},
		{"listen port 65536", edit("listen_address: 127.0.0.1:9108", "listen_address: 127.0.0.1:65536"), "listen_address"},
		{"listen named port", edit("listen_address: 127.0.0.1:9108", "listen_address: 127.0.0.1:http"), "listen_address"},
		{"listen empty", edit("listen_address: 127.0.0.1:9108", `listen_address: ""`), "listen_address"},

		{"tenancy other realm", edit("tenancy_ocid: "+testTenancy, "tenancy_ocid: ocid1.tenancy.oc2.region-1.aaaa_bb-cc.dd"), ""},
		{"tenancy wrong type", edit("tenancy_ocid: "+testTenancy, "tenancy_ocid: ocid1.user.oc1..secretid"), "auth.tenancy_ocid"},
		{"tenancy bad shape", edit("tenancy_ocid: "+testTenancy, "tenancy_ocid: ocid1.tenancy.oc1..SECRETID secretid"), "auth.tenancy_ocid"},
		{"tenancy missing", edit("tenancy_ocid: "+testTenancy, `tenancy_ocid: ""`), "auth.tenancy_ocid"},
		{"user other id", edit("user_ocid: "+testUser, "user_ocid: ocid1.user.oc1..anotherid"), ""},
		{"user wrong type", edit("user_ocid: "+testUser, "user_ocid: ocid1.tenancy.oc1..secretid"), "auth.user_ocid"},
		{"user too few parts", edit("user_ocid: "+testUser, "user_ocid: ocid1.user.secretid"), "auth.user_ocid"},
		{"compartment is tenancy", edit("compartment_ocid: "+testCompartment, "compartment_ocid: "+testTenancy), ""},
		{"compartment wrong type", edit("compartment_ocid: "+testCompartment, "compartment_ocid: ocid1.instance.oc1..secretid"), comp},
		{"compartment missing", edit("compartment_ocid: "+testCompartment, "compartment_ocid:"), comp},

		{"fingerprint other", edit(testFingerprint, "00:11:22:33:44:55:66:77:88:99:aa:bb:cc:dd:ee:ff"), ""},
		{"fingerprint unquoted digits", edit(`"`+testFingerprint+`"`, "10:11:22:33:44:55:66:77:88:99:10:11:12:13:14:15"), ""},
		{"fingerprint upper case", edit(testFingerprint, "12:34:56:78:90:AB:CD:EF:12:34:56:78:90:AB:CD:EF"), "auth.fingerprint"},
		{"fingerprint short", edit(testFingerprint, "12:34:56:78:90:ab:cd:ef"), "auth.fingerprint"},
		{"fingerprint missing", edit(`"`+testFingerprint+`"`, `""`), "auth.fingerprint"},

		{"key file other path", edit("private_key_file: "+testKeyFile, "private_key_file: /run/secrets/key.pem"), ""},
		{"key file relative", edit("private_key_file: "+testKeyFile, "private_key_file: relative/key.pem"), "auth.private_key_file"},
		{"key file missing", edit("private_key_file: "+testKeyFile, "private_key_file:"), "auth.private_key_file"},

		{"region other", edit("regions: [ap-seoul-1]", "regions: [us-ashburn-1, ap-chuncheon-1]"), ""},
		{"region underscores", edit("regions: [ap-seoul-1]", "regions: [ap-seoul-1, ap_seoul_1]"), "targets[0].regions[1]"},
		{"region upper case", edit("regions: [ap-seoul-1]", "regions: [AP-SEOUL-1]"), "targets[0].regions[0]"},
		{"region is ocid", edit("regions: [ap-seoul-1]", "regions: [ocid1.tenancy.oc1..secretid]"), "targets[0].regions[0]"},
		{"regions empty", edit("regions: [ap-seoul-1]", "regions: []"), "targets[0].regions"},

		{"namespace other", edit("namespace: oci_computeagent", "namespace: Custom_ns2"), ""},
		{"namespace leading digit", edit("namespace: oci_computeagent", "namespace: 9lives"), "targets[0].namespace"},
		{"namespace dash", edit("namespace: oci_computeagent", "namespace: oci-computeagent"), "targets[0].namespace"},
		{"namespace missing", edit("namespace: oci_computeagent", "namespace:"), "targets[0].namespace"},

		{"metric other", edit("name: CpuUtilization", "name: Memory_Utilization2"), ""},
		{"metric dash", edit("name: CpuUtilization", "name: Cpu-Utilization"), "targets[0].metrics[0].name"},
		{"metric query text", edit("name: CpuUtilization", `name: "CpuUtilization[1m].mean()"`), "targets[0].metrics[0].name"},
		{"metric missing", edit("name: CpuUtilization", `name: ""`), "targets[0].metrics[0].name"},

		{"resource group set", edit(`resource_group: ""`, "resource_group: frontend_1"), ""},
		{"resource group hyphen", edit(`resource_group: ""`, "resource_group: frontend-fleet"), ""},
		{"resource group punctuation", edit(`resource_group: ""`, "resource_group: queue.us$1"), ""},
		{"resource group invalid prefix", edit(`resource_group: ""`, "resource_group: -invalid"), "targets[0].resource_group"},
		{"resource group too long", edit(`resource_group: ""`, "resource_group: "+strings.Repeat("a", 256)), "targets[0].resource_group"},
		{"resource group space", edit(`resource_group: ""`, `resource_group: "front end"`), "targets[0].resource_group"},

		{"statistic sum", edit("[mean, max]", "[sum]"), ""},
		{"statistic min", edit("[mean, max]", "[min]"), ""},
		{"statistic count", edit("[mean, max]", "[count]"), ""},
		{"statistic rate", edit("[mean, max]", "[rate]"), ""},
		{"statistic p1", edit("[mean, max]", "[p1]"), ""},
		{"statistic p50", edit("[mean, max]", "[p50]"), ""},
		{"statistic p95", edit("[mean, max]", "[p95]"), ""},
		{"statistic p99", edit("[mean, max]", "[p99]"), ""},
		{"statistic p99.9", edit("[mean, max]", "[mean, p99.9]"), ""},
		{"statistic avg", edit("[mean, max]", "[avg]"), stat0},
		{"statistic upper case", edit("[mean, max]", "[mean, Max]"), stat1},
		{"statistic call", edit("[mean, max]", `[mean, "max()"]`), stat1},
		{"statistic p", edit("[mean, max]", "[mean, p]"), stat1},
		{"statistic p0", edit("[mean, max]", "[mean, p0]"), stat1},
		{"statistic p0.5", edit("[mean, max]", "[mean, p0.5]"), stat1},
		{"statistic p05", edit("[mean, max]", "[mean, p05]"), stat1},
		{"statistic p100", edit("[mean, max]", "[mean, p100]"), stat1},
		{"statistic p99.", edit("[mean, max]", "[mean, p99.]"), stat1},
		{"statistic empty", edit("[mean, max]", `[mean, max, ""]`), "targets[0].metrics[0].statistics[2]"},

		{"subtree with tenancy", edit("compartment_ocid: "+testCompartment, "compartment_ocid: "+testTenancy,
			"compartment_in_subtree: false", "compartment_in_subtree: true"), ""},
		{"subtree with compartment", edit("compartment_in_subtree: false", "compartment_in_subtree: true"), "targets[0].compartment_in_subtree"},

		{"targets empty", strings.SplitAfter(base, "targets:")[0] + " []\n", "targets"},
		{"targets missing", strings.Split(base, "targets:")[0], "targets"},
		{"metrics empty", strings.SplitAfter(base, "metrics:")[0] + " []\n", "targets[0].metrics"},

		{"unknown top key", base + "listen_adress: 127.0.0.1:1\n", `unknown key "listen_adress"`},
		{"unknown auth key", edit("  user_ocid:", "  passphrase: x\n  user_ocid:"), `unknown key "passphrase"`},
		{"unknown metric key", edit("      - name: CpuUtilization", "      - name: CpuUtilization\n        unit: percent"), `unknown key "unit"`},
		{"unknown key that is a value", base + "ocid1.tenancy.oc1..secretid: 1\n", "line 21: unknown key"},
		{"duplicate key", base + "listen_address: 127.0.0.1:1\n", "duplicate key"},
		{"wrong type", edit("compartment_in_subtree: false", "compartment_in_subtree: ocid1.tenancy.oc1..secretid"), "line 15: value has the wrong type"},
		{"targets not a list", strings.SplitAfter(base, "targets:")[0] + " secretid\n", "value has the wrong type"},
		{"syntax error", edit("auth:", "auth: [secretid"), "invalid YAML"},
		{"unknown anchor", edit("namespace: oci_computeagent", "namespace: *secretid"), "invalid YAML"},

		{"duplicate statistic", edit("[mean, max]", "[mean, max, mean]"), "targets[0].metrics[0].statistics[2]: duplicate job"},
		{"duplicate default statistic", edit("        statistics: [mean, max]", "      - name: MemoryUtilization\n      - name: MemoryUtilization"),
			"targets[0].metrics[2].statistics[0]: duplicate job"},
		{"duplicate region", edit("regions: [ap-seoul-1]", "regions: [ap-seoul-1, ap-seoul-1]"), stat0 + ": duplicate job for regions[1]"},
		{"duplicate target", base + strings.SplitAfter(base, "targets:\n")[1], "targets[1].metrics[0].statistics[0]: duplicate job"},
		{"same metric other resource group", base + strings.Replace(strings.SplitAfter(base, "targets:\n")[1],
			`resource_group: ""`, "resource_group: batch", 1), ""},
		{"same metric other region", base + strings.Replace(strings.SplitAfter(base, "targets:\n")[1],
			"ap-seoul-1", "ap-chuncheon-1", 1), ""},

		{"second document", base + "---\nlisten_address: 127.0.0.1:1\n", "more than one YAML document"},
		{"empty", "", "empty"},
		{"comments only", "# nothing here\n", "empty"},
		{"not a mapping", "- secretid\n", "value has the wrong type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Parse([]byte(tc.yaml))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				if c == nil || len(c.Jobs()) == 0 {
					t.Fatalf("accepted without jobs: %+v", c)
				}
				return
			}
			if err == nil {
				t.Fatalf("accepted, want an error naming %q", tc.wantErr)
			}
			if c != nil {
				t.Errorf("config returned together with an error")
			}
			if !strings.HasPrefix(err.Error(), "config: ") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to start with \"config: \" and name %q", err, tc.wantErr)
			}
			checkNoSecrets(t, err)
		})
	}
}

func TestRejectAmbiguousMetricFamily(t *testing.T) {
	other := strings.SplitAfter(base, "targets:\n")[1]
	for name, input := range map[string]string{
		"acronym": base + "      - name: CPUUtilization\n",
		"across regions": base + strings.NewReplacer("ap-seoul-1", "ap-chuncheon-1",
			"CpuUtilization", "cpu_utilization").Replace(other),
		"namespace prefix": base + strings.Replace(other, "oci_computeagent", "computeagent", 1),
		"field boundary": base + strings.NewReplacer("oci_computeagent", "oci_computeagent_cpu",
			"CpuUtilization", "Utilization").Replace(other),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Parse([]byte(input))
			if err == nil || cfg != nil {
				t.Fatal("accepted two different OCI sources for one Prometheus family")
			}
			if !strings.Contains(err.Error(), "statistics[") || !strings.Contains(err.Error(), "collision") {
				t.Errorf("missing source location or cause: %v", err)
			}
			checkNoSecrets(t, err)
		})
	}
	if _, err := Parse([]byte(base + "      - name: CPUUtilization\n        statistics: [min]\n")); err != nil {
		t.Fatalf("different statistics have different names: %v", err)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Parse([]byte(`auth:
  tenancy_ocid: ocid1.tenancy.oc1..exampleuniqueid
  user_ocid: ocid1.user.oc1..exampleuniqueid
  fingerprint: "12:34:56:78:90:ab:cd:ef:12:34:56:78:90:ab:cd:ef"
  private_key_file: /etc/oci_metrics_exporter/oci_api_key.pem
targets:
  - regions: [ap-seoul-1]
    compartment_ocid: ocid1.tenancy.oc1..exampleuniqueid
    namespace: oci_computeagent
    metrics:
      - name: CpuUtilization
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.ListenAddress != "127.0.0.1:9108" {
		t.Errorf("ListenAddress = %q, want 127.0.0.1:9108", c.ListenAddress)
	}
	if c.Interval != 5*time.Minute {
		t.Errorf("Interval = %v, want 5m", c.Interval)
	}
	if c.Delay != 3*time.Minute {
		t.Errorf("Delay = %v, want 3m", c.Delay)
	}
	if c.Timeout != 2*time.Minute {
		t.Errorf("Timeout = %v, want 2m", c.Timeout)
	}
	if c.MaxRequestsPerSecond != 5 {
		t.Errorf("MaxRequestsPerSecond = %v, want 5", c.MaxRequestsPerSecond)
	}
	want := []model.Job{{
		Region: "ap-seoul-1", CompartmentID: testTenancy, InSubtree: false,
		Namespace: "oci_computeagent", ResourceGroup: "", Metric: "CpuUtilization", Statistic: "mean",
	}}
	if got := c.Jobs(); !reflect.DeepEqual(got, want) {
		t.Errorf("Jobs() = %+v, want %+v", got, want)
	}
}

func TestConfigMatchesRequestLimits(t *testing.T) {
	for _, pair := range [][2]string{
		{"[mean, max]", "[p99.1234567]"},
		{"CpuUtilization", strings.Repeat("A", 256)},
		{"oci_computeagent", strings.Repeat("A", 256)},
		{"ap-seoul-1", "ap-" + strings.Repeat("a", 60) + "-1"},
	} {
		if _, err := Parse([]byte(edit(pair[0], pair[1]))); err == nil {
			t.Errorf("accepted a %s setting the client will reject", pair[0])
		}
	}
}

func TestExampleFile(t *testing.T) {
	// Load a private copy: the mode of the checked-out file depends on the
	// umask of whoever cloned the repository.
	data, err := os.ReadFile(filepath.Join("testdata", "example.yml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "example.yml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.ListenAddress != DefaultListenAddress || c.Interval != DefaultInterval || c.Delay != DefaultDelay ||
		c.Timeout != DefaultTimeout || c.MaxRequestsPerSecond != DefaultMaxRequestsPerSecond {
		t.Errorf("example does not show the defaults: %+v", c)
	}
	wantAuth := Auth{TenancyOCID: testTenancy, UserOCID: testUser, Fingerprint: testFingerprint, PrivateKeyFile: testKeyFile}
	if c.Auth != wantAuth {
		t.Errorf("Auth = %+v, want %+v", c.Auth, wantAuth)
	}
	job := func(region, namespace, metric, statistic string) model.Job {
		return model.Job{Region: region, CompartmentID: testCompartment, Namespace: namespace, Metric: metric, Statistic: statistic}
	}
	want := []model.Job{
		job("ap-seoul-1", "oci_computeagent", "CpuUtilization", "mean"),
		job("ap-seoul-1", "oci_computeagent", "CpuUtilization", "max"),
		job("ap-seoul-1", "oci_computeagent", "MemoryUtilization", "mean"),
		job("ap-seoul-1", "oci_lbaas", "HttpRequests", "sum"),
		job("ap-chuncheon-1", "oci_lbaas", "HttpRequests", "sum"),
	}
	if got := c.Jobs(); !reflect.DeepEqual(got, want) {
		t.Errorf("Jobs() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestJobsOrder(t *testing.T) {
	c, err := Parse([]byte(strings.SplitAfter(base, "targets:\n")[0] + `  - regions: [ap-seoul-1, ap-chuncheon-1]
    compartment_ocid: ocid1.tenancy.oc1..exampleuniqueid
    compartment_in_subtree: true
    namespace: oci_computeagent
    resource_group: batch
    metrics:
      - name: Zeta
        statistics: [sum, mean]
      - name: Alpha
        statistics: [p95]
  - regions: [ap-seoul-1]
    compartment_ocid: ocid1.compartment.oc1..exampleuniqueid
    namespace: oci_lbaas
    metrics:
      - name: HttpRequests
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	first := func(region, metric, statistic string) model.Job {
		return model.Job{Region: region, CompartmentID: testTenancy, InSubtree: true, Namespace: "oci_computeagent",
			ResourceGroup: "batch", Metric: metric, Statistic: statistic}
	}
	want := []model.Job{
		first("ap-seoul-1", "Zeta", "sum"),
		first("ap-seoul-1", "Zeta", "mean"),
		first("ap-seoul-1", "Alpha", "p95"),
		first("ap-chuncheon-1", "Zeta", "sum"),
		first("ap-chuncheon-1", "Zeta", "mean"),
		first("ap-chuncheon-1", "Alpha", "p95"),
		{Region: "ap-seoul-1", CompartmentID: testCompartment, Namespace: "oci_lbaas", Metric: "HttpRequests", Statistic: "mean"},
	}
	for i := 0; i < 2; i++ { // the same order on every call
		if got := c.Jobs(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Jobs() call %d =\n%+v\nwant\n%+v", i+1, got, want)
		}
	}
}

func TestJobCap(t *testing.T) {
	// One region, four statistics per metric: 500 metrics are exactly MaxJobs.
	build := func(metrics int, extra string) []byte {
		var b strings.Builder
		b.WriteString(strings.SplitAfter(base, "    metrics:\n")[0])
		for i := 0; i < metrics; i++ {
			fmt.Fprintf(&b, "      - name: Metric%d\n        statistics: [mean, max, min, sum]\n", i)
		}
		b.WriteString(extra)
		return []byte(b.String())
	}
	c, err := Parse(build(MaxJobs/4, ""))
	if err != nil {
		t.Fatalf("%d jobs rejected: %v", MaxJobs, err)
	}
	if n := len(c.Jobs()); n != 2000 {
		t.Fatalf("len(Jobs()) = %d, want 2000", n)
	}
	_, err = Parse(build(MaxJobs/4, "      - name: OneMore\n"))
	if err == nil {
		t.Fatalf("%d jobs accepted", MaxJobs+1)
	}
	if !strings.Contains(err.Error(), "config: targets: more than 2000 jobs") {
		t.Errorf("error = %q, want the job limit", err)
	}
	checkNoSecrets(t, err)
}

func TestLoadFileChecks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not checked on Windows")
	}
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil { // not subject to the umask
			t.Fatal(err)
		}
		return path
	}
	cases := []struct {
		name    string
		path    string
		wantErr string
	}{
		{"0600", write("owner.yml", 0o600), ""},
		{"0644", write("readable.yml", 0o644), ""},
		{"0400", write("readonly.yml", 0o400), ""},
		{"0666", write("world.yml", 0o666), "must not be writable by group or others"},
		{"0620", write("group.yml", 0o620), "must not be writable by group or others"},
		{"0602", write("other.yml", 0o602), "must not be writable by group or others"},
		{"directory", dir, "must be a regular file"},
		{"missing", filepath.Join(dir, "missing.yml"), "no such file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(tc.path)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				if len(c.Jobs()) != 2 {
					t.Fatalf("len(Jobs()) = %d, want 2", len(c.Jobs()))
				}
				return
			}
			if err == nil {
				t.Fatalf("accepted, want an error with %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tc.wantErr)
			}
			checkNoSecrets(t, err)
		})
	}

	t.Run("symlink to a private file", func(t *testing.T) {
		link := filepath.Join(dir, "link.yml")
		if err := os.Symlink(filepath.Join(dir, "owner.yml"), link); err != nil {
			t.Skip(err)
		}
		if _, err := Load(link); err != nil {
			t.Fatalf("rejected: %v", err)
		}
	})

	t.Run("invalid content", func(t *testing.T) {
		path := filepath.Join(dir, "invalid.yml")
		if err := os.WriteFile(path, []byte(edit("interval: 5m", "interval: 2m")), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "collection.interval") {
			t.Fatalf("error = %v, want collection.interval", err)
		}
		checkNoSecrets(t, err)
	})
}
