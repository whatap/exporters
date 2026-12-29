// Package config loads and validates the exporter configuration file.
//
// Error messages name the YAML path of the problem (or the line for errors
// found while decoding) and never repeat a configured value, so an OCID, the
// key fingerprint or the key path cannot end up in a log through them.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/whatap/oci_metrics_exporter/model"
)

// Defaults and limits.
const (
	DefaultListenAddress        = "127.0.0.1:9108"
	DefaultInterval             = 5 * time.Minute
	DefaultDelay                = 3 * time.Minute
	DefaultTimeout              = 2 * time.Minute
	DefaultMaxRequestsPerSecond = 5.0
	DefaultStatistic            = "mean"

	// MaxJobs is the largest number of jobs one configuration may define.
	MaxJobs = 2000

	maxDelay             = 30 * time.Minute
	minTimeout           = 10 * time.Second
	maxTimeout           = 10 * time.Minute
	maxRequestsPerSecond = 10.0
	maxFileBytes         = 1 << 20
)

// Config is the validated configuration.
type Config struct {
	ListenAddress        string
	Auth                 Auth
	Interval             time.Duration // poll period and MQL interval: 1m, 5m or 1h
	Delay                time.Duration
	Timeout              time.Duration // per round
	MaxRequestsPerSecond float64
	Targets              []Target
}

// Auth is the API signing key identity. The key file is read by the signer
// package, not here.
type Auth struct {
	TenancyOCID    string
	UserOCID       string
	Fingerprint    string
	PrivateKeyFile string
}

// Target is one namespace of one compartment, read in one or more regions.
type Target struct {
	Regions              []string
	CompartmentOCID      string
	CompartmentInSubtree bool
	Namespace            string
	ResourceGroup        string
	Metrics              []Metric
}

// Metric is one metric name with the statistics to read for it.
type Metric struct {
	Name       string
	Statistics []string
}

type rawConfig struct {
	ListenAddress *string       `yaml:"listen_address"`
	Auth          rawAuth       `yaml:"auth"`
	Collection    rawCollection `yaml:"collection"`
	Targets       []rawTarget   `yaml:"targets"`
}

type rawAuth struct {
	TenancyOCID    string `yaml:"tenancy_ocid"`
	UserOCID       string `yaml:"user_ocid"`
	Fingerprint    string `yaml:"fingerprint"`
	PrivateKeyFile string `yaml:"private_key_file"`
}

type rawCollection struct {
	Interval             *string  `yaml:"interval"`
	Delay                *string  `yaml:"delay"`
	Timeout              *string  `yaml:"timeout"`
	MaxRequestsPerSecond *float64 `yaml:"max_requests_per_second"`
}

type rawTarget struct {
	Regions              []string    `yaml:"regions"`
	CompartmentOCID      string      `yaml:"compartment_ocid"`
	CompartmentInSubtree bool        `yaml:"compartment_in_subtree"`
	Namespace            string      `yaml:"namespace"`
	ResourceGroup        string      `yaml:"resource_group"`
	Metrics              []rawMetric `yaml:"metrics"`
}

type rawMetric struct {
	Name       string   `yaml:"name"`
	Statistics []string `yaml:"statistics"`
}

var (
	reOCID        = regexp.MustCompile(`^ocid1\.[a-z0-9]+\.[a-z0-9-]*\.[a-z0-9-]*\.[a-z0-9._-]+$`)
	reFingerprint = regexp.MustCompile(`^([0-9a-f]{2}:){15}[0-9a-f]{2}$`)
	reRegion      = regexp.MustCompile(`^[a-z]{2,}-[a-z]+-[0-9]+$`)
	reName        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	rePercentile  = regexp.MustCompile(`^p[1-9][0-9]?(\.[0-9]{1,6})?$`)

	reYAMLLine     = regexp.MustCompile(`^line ([0-9]+): `)
	reUnknownField = regexp.MustCompile(`^line [0-9]+: field (.*) not found in type `)
	reSafeKey      = regexp.MustCompile(`^[a-z][a-z_]*$`)
)

const (
	prefixTenancy     = "ocid1.tenancy."
	prefixUser        = "ocid1.user."
	prefixCompartment = "ocid1.compartment."
)

// Load reads and validates the configuration file at path. The file must be a
// regular file that neither its group nor other users can write.
func Load(path string) (*Config, error) {
	// Stat first so a FIFO or a device is refused without opening it.
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := checkFileMode(info); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	defer f.Close()
	// Check again on the open handle: this is the file that is read.
	if info, err = f.Stat(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := checkFileMode(info); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return Parse(data)
}

func checkFileMode(info os.FileInfo) error {
	if !info.Mode().IsRegular() {
		return errors.New("config: the config file must be a regular file")
	}
	// Windows does not report meaningful group and other permission bits.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o022 != 0 {
		return errors.New("config: the config file must not be writable by group or others (chmod go-w)")
	}
	return nil
}

// Parse validates a configuration given as YAML bytes.
func Parse(data []byte) (*Config, error) {
	if len(data) > maxFileBytes {
		return nil, errors.New("config: the config file is larger than 1 MiB")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var raw rawConfig
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config: the config file is empty")
		}
		return nil, cleanYAMLError(err)
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case err == nil:
		return nil, errors.New("config: more than one YAML document")
	case !errors.Is(err, io.EOF):
		return nil, cleanYAMLError(err)
	}
	return build(&raw)
}

// Jobs expands the targets into one job per region, metric and statistic, in
// the configured order: targets, then regions, then metrics, then statistics.
func (c *Config) Jobs() []model.Job {
	var jobs []model.Job
	for _, t := range c.Targets {
		for _, region := range t.Regions {
			for _, m := range t.Metrics {
				for _, statistic := range m.Statistics {
					jobs = append(jobs, model.Job{
						Region:        region,
						CompartmentID: t.CompartmentOCID,
						InSubtree:     t.CompartmentInSubtree,
						Namespace:     t.Namespace,
						ResourceGroup: t.ResourceGroup,
						Metric:        m.Name,
						Statistic:     statistic,
					})
				}
			}
		}
	}
	return jobs
}

func fail(path, format string, args ...any) error {
	return fmt.Errorf("config: %s: %s", path, fmt.Sprintf(format, args...))
}

func build(raw *rawConfig) (*Config, error) {
	c := &Config{
		ListenAddress:        DefaultListenAddress,
		MaxRequestsPerSecond: DefaultMaxRequestsPerSecond,
	}

	if raw.ListenAddress != nil {
		c.ListenAddress = *raw.ListenAddress
	}
	if !validListenAddress(c.ListenAddress) {
		return nil, fail("listen_address", "must be host:port with a port from 1 to 65535")
	}

	if err := checkOCID("auth.tenancy_ocid", raw.Auth.TenancyOCID, prefixTenancy); err != nil {
		return nil, err
	}
	if err := checkOCID("auth.user_ocid", raw.Auth.UserOCID, prefixUser); err != nil {
		return nil, err
	}
	switch {
	case raw.Auth.Fingerprint == "":
		return nil, fail("auth.fingerprint", "is required")
	case !reFingerprint.MatchString(raw.Auth.Fingerprint):
		return nil, fail("auth.fingerprint", "must be 16 lowercase hex pairs separated by colons")
	}
	switch {
	case raw.Auth.PrivateKeyFile == "":
		return nil, fail("auth.private_key_file", "is required")
	case !filepath.IsAbs(raw.Auth.PrivateKeyFile):
		return nil, fail("auth.private_key_file", "must be an absolute path")
	}
	c.Auth = Auth{
		TenancyOCID:    raw.Auth.TenancyOCID,
		UserOCID:       raw.Auth.UserOCID,
		Fingerprint:    raw.Auth.Fingerprint,
		PrivateKeyFile: raw.Auth.PrivateKeyFile,
	}

	var err error
	if c.Interval, err = duration("collection.interval", raw.Collection.Interval, DefaultInterval); err != nil {
		return nil, err
	}
	if c.Interval != time.Minute && c.Interval != 5*time.Minute && c.Interval != time.Hour {
		return nil, fail("collection.interval", "must be 1m, 5m or 1h")
	}
	if c.Delay, err = duration("collection.delay", raw.Collection.Delay, DefaultDelay); err != nil {
		return nil, err
	}
	if c.Delay < 0 || c.Delay > maxDelay {
		return nil, fail("collection.delay", "must be from 0 to 30m")
	}
	if c.Timeout, err = duration("collection.timeout", raw.Collection.Timeout, DefaultTimeout); err != nil {
		return nil, err
	}
	if c.Timeout < minTimeout || c.Timeout > maxTimeout {
		return nil, fail("collection.timeout", "must be from 10s to 10m")
	}
	if raw.Collection.MaxRequestsPerSecond != nil {
		c.MaxRequestsPerSecond = *raw.Collection.MaxRequestsPerSecond
	}
	// Written so that NaN is rejected too.
	if _, ok := model.RequestSpacing(c.MaxRequestsPerSecond); !ok || c.MaxRequestsPerSecond > maxRequestsPerSecond {
		return nil, fail("collection.max_requests_per_second", "must be positive, at most 10 and yield a representable interval")
	}

	if c.Targets, err = buildTargets(raw.Targets); err != nil {
		return nil, err
	}
	return c, nil
}

// jobPos is where a job comes from in the file, for the duplicate message.
type jobPos struct{ target, region, metric, statistic int }

func buildTargets(raw []rawTarget) ([]Target, error) {
	if len(raw) == 0 {
		return nil, fail("targets", "at least one target is required")
	}
	targets := make([]Target, 0, len(raw))
	seen := make(map[model.Job]jobPos)
	families := make(model.Families)
	total := 0
	for ti, rt := range raw {
		tp := fmt.Sprintf("targets[%d]", ti)
		if len(rt.Regions) == 0 {
			return nil, fail(tp+".regions", "at least one region is required")
		}
		for ri, region := range rt.Regions {
			if len(region) > 64 || !reRegion.MatchString(region) {
				return nil, fail(fmt.Sprintf("%s.regions[%d]", tp, ri), "must be a region identifier such as ap-seoul-1")
			}
		}
		if err := checkOCID(tp+".compartment_ocid", rt.CompartmentOCID, prefixCompartment, prefixTenancy); err != nil {
			return nil, err
		}
		if rt.CompartmentInSubtree && !strings.HasPrefix(rt.CompartmentOCID, prefixTenancy) {
			return nil, fail(tp+".compartment_in_subtree", "may be true only when compartment_ocid is a tenancy OCID")
		}
		if len(rt.Namespace) > 255 || !reName.MatchString(rt.Namespace) {
			return nil, fail(tp+".namespace", "must start with a letter and contain only letters, digits and underscores")
		}
		if !model.ValidResourceGroup(rt.ResourceGroup) {
			return nil, fail(tp+".resource_group", "must start with a letter and use at most 255 letters, digits, dots, underscores, dollar signs or hyphens")
		}
		if len(rt.Metrics) == 0 {
			return nil, fail(tp+".metrics", "at least one metric is required")
		}
		t := Target{
			Regions:              append([]string(nil), rt.Regions...),
			CompartmentOCID:      rt.CompartmentOCID,
			CompartmentInSubtree: rt.CompartmentInSubtree,
			Namespace:            rt.Namespace,
			ResourceGroup:        rt.ResourceGroup,
			Metrics:              make([]Metric, 0, len(rt.Metrics)),
		}
		for mi, rm := range rt.Metrics {
			mp := fmt.Sprintf("%s.metrics[%d]", tp, mi)
			if len(rm.Name) > 255 || !reName.MatchString(rm.Name) {
				return nil, fail(mp+".name", "must start with a letter and contain only letters, digits and underscores")
			}
			statistics := append([]string(nil), rm.Statistics...)
			if len(statistics) == 0 {
				statistics = []string{DefaultStatistic}
			}
			for si, statistic := range statistics {
				if !validStatistic(statistic) {
					return nil, fail(fmt.Sprintf("%s.statistics[%d]", mp, si),
						"must be mean, sum, max, min, count, rate or a percentile such as p50, p95 or p99.9")
				}
			}
			t.Metrics = append(t.Metrics, Metric{Name: rm.Name, Statistics: statistics})
		}

		for ri, region := range t.Regions {
			for mi, m := range t.Metrics {
				for si, statistic := range m.Statistics {
					total++
					if total > MaxJobs {
						return nil, fail("targets", "more than %d jobs (regions x metrics x statistics over all targets)", MaxJobs)
					}
					job := model.Job{
						Region:        region,
						CompartmentID: t.CompartmentOCID,
						InSubtree:     t.CompartmentInSubtree,
						Namespace:     t.Namespace,
						ResourceGroup: t.ResourceGroup,
						Metric:        m.Name,
						Statistic:     statistic,
					}
					if first, dup := seen[job]; dup {
						return nil, fail(fmt.Sprintf("%s.metrics[%d].statistics[%d]", tp, mi, si),
							"duplicate job for regions[%d]: same as targets[%d].metrics[%d].statistics[%d] for regions[%d]",
							ri, first.target, first.metric, first.statistic, first.region)
					}
					if _, ok := families.Register(job); !ok {
						return nil, fail(fmt.Sprintf("%s.metrics[%d].statistics[%d]", tp, mi, si),
							"metric name collision: a different OCI source produces the same Prometheus name")
					}
					seen[job] = jobPos{target: ti, region: ri, metric: mi, statistic: si}
				}
			}
		}
		targets = append(targets, t)
	}
	return targets, nil
}

func checkOCID(path, value string, prefixes ...string) error {
	if value == "" {
		return fail(path, "is required")
	}
	if len(value) <= 255 && reOCID.MatchString(value) {
		for _, p := range prefixes {
			if strings.HasPrefix(value, p) {
				return nil
			}
		}
	}
	return fail(path, "must be an OCID that starts with %s", strings.Join(prefixes, " or "))
}

func duration(path string, value *string, def time.Duration) (time.Duration, error) {
	if value == nil {
		return def, nil
	}
	d, err := time.ParseDuration(*value)
	if err != nil {
		// The parse error repeats the value, so it is not passed on.
		return 0, fail(path, "must be a duration such as 30s, 5m or 1h")
	}
	return d, nil
}

func validListenAddress(s string) bool {
	_, port, err := net.SplitHostPort(s)
	if err != nil || port == "" || len(port) > 5 {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func validStatistic(s string) bool {
	switch s {
	case "mean", "sum", "max", "min", "count", "rate":
		return true
	}
	return rePercentile.MatchString(s)
}

// cleanYAMLError rewrites a yaml.v3 error into a message that keeps the line
// number and the kind of problem but none of the text of the file: yaml.v3
// quotes values and keys in several of its messages.
func cleanYAMLError(err error) error {
	var te *yaml.TypeError
	if errors.As(err, &te) {
		parts := make([]string, 0, len(te.Errors))
		for _, msg := range te.Errors {
			parts = append(parts, cleanTypeError(msg))
		}
		return fmt.Errorf("config: %s", strings.Join(parts, "; "))
	}
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	if strings.ContainsAny(msg, "\"'`") {
		// A quoted part may be text from the file.
		if m := reYAMLLine.FindStringSubmatch(msg); m != nil {
			return fmt.Errorf("config: line %s: invalid YAML", m[1])
		}
		return errors.New("config: invalid YAML")
	}
	return fmt.Errorf("config: invalid YAML: %s", msg)
}

func cleanTypeError(msg string) string {
	line := ""
	if m := reYAMLLine.FindStringSubmatch(msg); m != nil {
		line = "line " + m[1] + ": "
	}
	switch {
	case reUnknownField.MatchString(msg):
		key := reUnknownField.FindStringSubmatch(msg)[1]
		if reSafeKey.MatchString(key) {
			return fmt.Sprintf("%sunknown key %q", line, key)
		}
		return line + "unknown key"
	case strings.Contains(msg, " already defined at line ") || strings.Contains(msg, " already set in type "):
		return line + "duplicate key"
	case strings.Contains(msg, ": cannot unmarshal "):
		// The Go type after the last " into " comes from this package, not from the file.
		want := ""
		if i := strings.LastIndex(msg, " into "); i >= 0 {
			want = wantedKind(msg[i+len(" into "):])
		}
		return line + "value has the wrong type" + want
	}
	return line + "invalid value"
}

func wantedKind(goType string) string {
	switch {
	case goType == "bool":
		return ", want true or false"
	case goType == "float64":
		return ", want a number"
	case goType == "string":
		return ", want a string"
	case strings.HasPrefix(goType, "[]"):
		return ", want a list"
	case strings.HasPrefix(goType, "config."):
		return ", want a mapping"
	}
	return ""
}
