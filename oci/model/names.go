package model

import (
	"regexp"
	"strings"
)

var resourceGroup = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._$-]*$`)

// ValidResourceGroup checks the optional request filter before a query is sent.
func ValidResourceGroup(s string) bool {
	return s == "" || (len(s) <= 255 && resourceGroup.MatchString(s))
}

type source struct{ namespace, metric, statistic string }

// Families tracks a single source identity per Prometheus family. A change
// of scope (region, compartment or resource group) only affects the labels.
type Families map[string]source

// Register returns the normalized family name and whether it is unambiguous.
// A name that cannot be rendered is left to the caller's validation policy.
func (f Families) Register(j Job) (string, bool) {
	name := MetricName(j.Namespace, j.Metric, j.Statistic)
	if name == "" {
		return "", true
	}
	id := source{j.Namespace, j.Metric, j.Statistic}
	if prev, ok := f[name]; ok && prev != id {
		return name, false
	}
	f[name] = id
	return name, true
}

// MetricName returns the Prometheus metric name of an OCI metric:
// "oci_" + namespace without a leading "oci_" + "_" + snake_case(metric) +
// "_" + statistic, reduced to [a-z0-9_]. It returns "" when one of the three
// parts has no usable character.
func MetricName(namespace, metric, statistic string) string {
	ns := strings.TrimPrefix(clean(namespace), "oci_")
	m := snake(metric)
	st := clean(statistic)
	if ns == "" || m == "" || st == "" {
		return ""
	}
	return "oci_" + ns + "_" + m + "_" + st
}

// LabelName returns the Prometheus label name of an OCI dimension key. A key
// that converts to a fixed label name, to an empty string, or to a name that
// starts with a digit or with "__" gets the prefix "dimension_".
func LabelName(dimension string) string {
	n := snake(dimension)
	switch {
	case n == "", n == "region", n == "compartment_id", n == "resource_group",
		n[0] >= '0' && n[0] <= '9', strings.HasPrefix(n, "__"):
		return "dimension_" + n
	}
	return n
}

// snake converts camel case to snake case and then applies clean. It puts "_"
// between a lowercase letter or digit and an uppercase letter, and between an
// acronym and a following capitalised word (HTTPCode -> http_code).
func snake(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i, c := range r {
		if i > 0 && isUpper(c) {
			p := r[i-1]
			if isLower(p) || isDigit(p) || (isUpper(p) && i+1 < len(r) && isLower(r[i+1])) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(c)
	}
	return clean(b.String())
}

// clean lowercases s, maps every character outside [a-z0-9_] to "_",
// collapses runs of "_" and trims them at both ends.
func clean(s string) string {
	var b strings.Builder
	gap := false
	for _, c := range s {
		if isUpper(c) {
			c += 'a' - 'A'
		}
		if !isLower(c) && !isDigit(c) {
			gap = true
			continue
		}
		if gap && b.Len() > 0 {
			b.WriteByte('_')
		}
		gap = false
		b.WriteByte(byte(c))
	}
	return b.String()
}

func isUpper(c rune) bool { return c >= 'A' && c <= 'Z' }
func isLower(c rune) bool { return c >= 'a' && c <= 'z' }
func isDigit(c rune) bool { return c >= '0' && c <= '9' }
