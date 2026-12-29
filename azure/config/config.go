package config

import (
	"fmt"
	"io/ioutil"
	"os"
	"regexp"
	"strings"
	"sync"

	yaml "gopkg.in/yaml.v2"
)

// Config - Azure exporter configuration
type Config struct {
	ActiveDirectoryAuthorityURL string          `yaml:"active_directory_authority_url"`
	ResourceManagerURL          string          `yaml:"resource_manager_url"`
	Credentials                 Credentials     `yaml:"credentials"`
	Targets                     []Target        `yaml:"targets,omitempty"`
	ResourceGroups              []ResourceGroup `yaml:"resource_groups,omitempty"`
	ResourceTags                []ResourceTag   `yaml:"resource_tags,omitempty"`
	CollectionStatus            string          `yaml:"collection_status"`

	// Catches all undefined fields and must be empty after parsing.
	XXX map[string]interface{} `yaml:",inline"`
}

// Values of collection_status: which metrics the exporter publishes about its
// own collection.
const (
	CollectionStatusNone    = "none"
	CollectionStatusSummary = "summary"
	CollectionStatusDetail  = "detail"
)

// SafeConfig - mutex protected config for live reloads.
type SafeConfig struct {
	sync.RWMutex
	C *Config
}

// ReloadConfig - allows for live reloads of the configuration file.
func (sc *SafeConfig) ReloadConfig(confFile string) (err error) {
	var c = &Config{
		ActiveDirectoryAuthorityURL: "https://login.microsoftonline.com/",
		ResourceManagerURL:          "https://management.azure.com/",
		CollectionStatus:            CollectionStatusSummary,
	}

	yamlFile, err := ioutil.ReadFile(confFile)
	if err != nil {
		return fmt.Errorf("Error reading config file: %s", err)
	}

	if err := yaml.Unmarshal(yamlFile, c); err != nil {
		return fmt.Errorf("Error parsing config file: %s", err)
	}

	c.Credentials.applyEnvOverrides()

	if err := c.Validate(); err != nil {
		return fmt.Errorf("Error validating config file: %s", err)
	}

	sc.Lock()
	sc.C = c
	sc.Unlock()

	return nil
}

var validAggregations = []string{"Total", "Average", "Minimum", "Maximum", "Count"}

func (c *Config) Validate() (err error) {
	switch c.CollectionStatus {
	case "", CollectionStatusNone, CollectionStatusSummary, CollectionStatusDetail:
	default:
		return fmt.Errorf("collection_status %q must be one of %s, %s, %s", c.CollectionStatus, CollectionStatusNone, CollectionStatusSummary, CollectionStatusDetail)
	}

	for _, t := range c.Targets {
		if err := c.validateAggregations(t.Aggregations); err != nil {
			return err
		}
		for _, m := range t.Metrics {
			if err := c.validateMetric(m); err != nil {
				return err
			}
		}

		if len(t.Resource) == 0 {
			return fmt.Errorf("name needs to be specified in each resource")
		}

		if !strings.HasPrefix(t.Resource, "/") {
			return fmt.Errorf("Resource path %q must start with a /", t.Resource)
		}

		if len(t.Metrics) == 0 {
			return fmt.Errorf("At least one metric needs to be specified in each resource")
		}
	}

	for _, t := range c.ResourceGroups {
		if err := c.validateAggregations(t.Aggregations); err != nil {
			return err
		}
		for _, m := range t.Metrics {
			if err := c.validateMetric(m); err != nil {
				return err
			}
		}

		if len(t.ResourceGroup) == 0 {
			return fmt.Errorf("resource_group needs to be specified in each resource group")
		}

		if len(t.ResourceTypes) == 0 {
			return fmt.Errorf("At lease one resource type needs to be specified in each resource group")
		}

		if len(t.Metrics) == 0 {
			return fmt.Errorf("At least one metric needs to be specified in each resource group")
		}
	}

	for _, t := range c.ResourceTags {
		if err := c.validateAggregations(t.Aggregations); err != nil {
			return err
		}
		for _, m := range t.Metrics {
			if err := c.validateMetric(m); err != nil {
				return err
			}
		}

		if len(t.ResourceTagName) == 0 {
			return fmt.Errorf("resource_tag_name needs to be specified in each resource tag")
		}

		if len(t.ResourceTagValue) == 0 {
			return fmt.Errorf("resource_tag_value needs to be specified in each resource tag")
		}

		if len(t.Metrics) == 0 {
			return fmt.Errorf("At least one metric needs to be specified in each resource tag")
		}
	}

	return nil
}

func (c *Config) validateAggregations(aggregations []string) error {
	for _, a := range aggregations {
		ok := false
		for _, valid := range validAggregations {
			if a == valid {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("%s is not one of the valid aggregations (%v)", a, validAggregations)
		}
	}

	return nil
}

// validateMetric checks one metric entry: its aggregations and the dimension
// split settings that become the Azure Monitor $filter and top parameters.
func (c *Config) validateMetric(m Metric) error {
	if err := c.validateAggregations(m.Aggregations); err != nil {
		return err
	}

	seen := make(map[string]bool, len(m.Dimensions))
	for _, d := range m.Dimensions {
		if strings.TrimSpace(d) == "" {
			return fmt.Errorf("metric %s: dimension name must not be empty", m.Name)
		}
		// The name goes into "<name> eq '*'" unescaped.
		if strings.Contains(d, "'") {
			return fmt.Errorf("metric %s: dimension %q must not contain a single quote", m.Name, d)
		}
		// Label names are lowercased, so these would collide.
		key := strings.ToLower(d)
		if seen[key] {
			return fmt.Errorf("metric %s: dimension %q is listed more than once", m.Name, d)
		}
		seen[key] = true
	}

	if m.Top < 0 {
		return fmt.Errorf("metric %s: top must not be negative", m.Name)
	}
	if m.Top > 0 && len(m.Dimensions) == 0 {
		return fmt.Errorf("metric %s: top is only used with dimensions", m.Name)
	}
	return nil
}

// Credentials - Azure credentials
type Credentials struct {
	SubscriptionID string `yaml:"subscription_id"`
	ClientID       string `yaml:"client_id"`
	ClientSecret   string `yaml:"client_secret"`
	TenantID       string `yaml:"tenant_id"`

	XXX map[string]interface{} `yaml:",inline"`
}

// Redacted returns the configuration in use as YAML. Every credential field is
// replaced by a marker that only tells whether it is set. The other fields hold
// no secrets: unknown ones, which could, are refused when loading or left out.
func (c *Config) Redacted() ([]byte, error) {
	mark := func(s string) string {
		if s == "" {
			return "(not set)"
		}
		return "(set)"
	}
	shown := *c
	shown.Credentials = Credentials{
		SubscriptionID: mark(c.Credentials.SubscriptionID),
		ClientID:       mark(c.Credentials.ClientID),
		ClientSecret:   mark(c.Credentials.ClientSecret),
		TenantID:       mark(c.Credentials.TenantID),
	}
	// Tag entries are the only ones that accept unknown fields.
	shown.ResourceTags = append([]ResourceTag(nil), c.ResourceTags...)
	for i := range shown.ResourceTags {
		shown.ResourceTags[i].XXX = nil
	}
	return yaml.Marshal(&shown)
}

// applyEnvOverrides overrides credential fields with environment variables if set.
// Environment variables take precedence over YAML config values.
//
//	AZURE_SUBSCRIPTION_ID
//	AZURE_TENANT_ID
//	AZURE_CLIENT_ID
//	AZURE_CLIENT_SECRET
func (cred *Credentials) applyEnvOverrides() {
	if v := os.Getenv("AZURE_SUBSCRIPTION_ID"); v != "" {
		cred.SubscriptionID = v
	}
	if v := os.Getenv("AZURE_TENANT_ID"); v != "" {
		cred.TenantID = v
	}
	if v := os.Getenv("AZURE_CLIENT_ID"); v != "" {
		cred.ClientID = v
	}
	if v := os.Getenv("AZURE_CLIENT_SECRET"); v != "" {
		cred.ClientSecret = v
	}
}

// Target represents Azure target resource and its associated metric definitions
type Target struct {
	Resource        string   `yaml:"resource"`
	MetricNamespace string   `yaml:"metric_namespace,omitempty"`
	Metrics         []Metric `yaml:"metrics"`
	Aggregations    []string `yaml:"aggregations,omitempty"`

	XXX map[string]interface{} `yaml:",inline"`
}

// ResourceGroup represents Azure target resource group and its associated metric definitions
type ResourceGroup struct {
	ResourceGroup         string   `yaml:"resource_group"`
	MetricNamespace       string   `yaml:"metric_namespace,omitempty"`
	ResourceTypes         []string `yaml:"resource_types"`
	ResourceNameIncludeRe []Regexp `yaml:"resource_name_include_re,omitempty"`
	ResourceNameExcludeRe []Regexp `yaml:"resource_name_exclude_re,omitempty"`
	Metrics               []Metric `yaml:"metrics"`
	Aggregations          []string `yaml:"aggregations,omitempty"`

	XXX map[string]interface{} `yaml:",inline"`
}

// ResourceTag selects resources with tag name and tag value
type ResourceTag struct {
	ResourceTagName  string   `yaml:"resource_tag_name"`
	ResourceTagValue string   `yaml:"resource_tag_value"`
	MetricNamespace  string   `yaml:"metric_namespace,omitempty"`
	ResourceTypes    []string `yaml:"resource_types"`
	Metrics          []Metric `yaml:"metrics"`
	Aggregations     []string `yaml:"aggregations,omitempty"`

	XXX map[string]interface{} `yaml:",inline"`
}

// Metric defines metric name, optional per-metric aggregations and the
// dimensions to split the metric by (one time series per dimension value).
type Metric struct {
	Name         string   `yaml:"name"`
	Aggregations []string `yaml:"aggregations,omitempty"`
	Dimensions   []string `yaml:"dimensions,omitempty"`
	Top          int      `yaml:"top,omitempty"`

	XXX map[string]interface{} `yaml:",inline"`
}

// Regexp encapsulates a regexp.Regexp and makes it YAML marshalable.
type Regexp struct {
	*regexp.Regexp
}

// MarshalYAML implements the yaml.Marshaler interface. It returns the expression
// as it was configured, without the anchors added when loading.
func (re Regexp) MarshalYAML() (interface{}, error) {
	if re.Regexp == nil {
		return "", nil
	}
	return strings.TrimSuffix(strings.TrimPrefix(re.String(), "^(?:"), ")$"), nil
}

func checkOverflow(m map[string]interface{}, ctx string) error {
	if len(m) > 0 {
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		return fmt.Errorf("unknown fields in %s: %s", ctx, strings.Join(keys, ", "))
	}
	return nil
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (s *Config) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type plain Config
	if err := unmarshal((*plain)(s)); err != nil {
		return err
	}
	if err := checkOverflow(s.XXX, "config"); err != nil {
		return err
	}
	return nil
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (s *Credentials) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type plain Credentials
	if err := unmarshal((*plain)(s)); err != nil {
		return err
	}
	if err := checkOverflow(s.XXX, "config"); err != nil {
		return err
	}
	return nil
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (s *Metric) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type plain Metric
	if err := unmarshal((*plain)(s)); err != nil {
		return err
	}
	if err := checkOverflow(s.XXX, "config"); err != nil {
		return err
	}
	return nil
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (s *Target) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type plain Target
	if err := unmarshal((*plain)(s)); err != nil {
		return err
	}
	if err := checkOverflow(s.XXX, "config"); err != nil {
		return err
	}
	return nil
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (s *ResourceGroup) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type plain ResourceGroup
	if err := unmarshal((*plain)(s)); err != nil {
		return err
	}
	if err := checkOverflow(s.XXX, "config"); err != nil {
		return err
	}
	return nil
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (re *Regexp) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	regex, err := regexp.Compile("^(?:" + s + ")$")
	if err != nil {
		return err
	}
	re.Regexp = regex
	return nil
}
