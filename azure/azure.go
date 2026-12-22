package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/RobustPerception/azure_metrics_exporter/config"
)

var (
	apiVersionDate = regexp.MustCompile("^\\d{4}-\\d{2}-\\d{2}")
)

// AzureMetricDefinitionResponse represents metric definition response for a given resource from Azure.
type AzureMetricDefinitionResponse struct {
	MetricDefinitionResponses []metricDefinitionResponse `json:"value"`
}

type metricDefinitionResponse struct {
	Dimensions []struct {
		LocalizedValue string `json:"localizedValue"`
		Value          string `json:"value"`
	} `json:"dimensions"`
	ID                   string `json:"id"`
	IsDimensionRequired  bool   `json:"isDimensionRequired"`
	MetricAvailabilities []struct {
		Retention string `json:"retention"`
		TimeGrain string `json:"timeGrain"`
	} `json:"metricAvailabilities"`
	Name struct {
		LocalizedValue string `json:"localizedValue"`
		Value          string `json:"value"`
	} `json:"name"`
	PrimaryAggregationType    string   `json:"primaryAggregationType"`
	SupportedAggregationTypes []string `json:"supportedAggregationTypes"`
	ResourceID                string   `json:"resourceId"`
	Unit                      string   `json:"unit"`
}

// MetricNamespaceCollectionResponse represents metric namespace response for a given resource from Azure.
type MetricNamespaceCollectionResponse struct {
	MetricNamespaceCollection []metricNamespaceResponse `json:"value"`
}

type metricNamespaceResponse struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	Classification string `json:"classification"`
	Properties     struct {
		MetricNamespaceName string `json:"metricNamespaceName"`
	} `json:"properties"`
}

// AzureMetricValueResponse represents a metric value response for a given metric definition.
type AzureMetricValueResponse struct {
	Value []struct {
		Timeseries []struct {
			// One entry per dimension the series was split by.
			Metadatavalues []struct {
				Name struct {
					LocalizedValue string `json:"localizedValue"`
					Value          string `json:"value"`
				} `json:"name"`
				Value string `json:"value"`
			} `json:"metadatavalues"`
			Data []metricPoint `json:"data"`
		} `json:"timeseries"`
		ID   string `json:"id"`
		Name struct {
			LocalizedValue string `json:"localizedValue"`
			Value          string `json:"value"`
		} `json:"name"`
		Type string `json:"type"`
		Unit string `json:"unit"`
	} `json:"value"`
}

// metricPoint is one interval of a time series. Azure leaves out an aggregation
// that has no value in the interval.
type metricPoint struct {
	TimeStamp string   `json:"timeStamp"`
	Total     *float64 `json:"total"`
	Average   *float64 `json:"average"`
	Minimum   *float64 `json:"minimum"`
	Maximum   *float64 `json:"maximum"`
	Count     *float64 `json:"count"`
}

type AzureBatchMetricResponse struct {
	Responses []struct {
		HttpStatusCode int             `json:"httpStatusCode"`
		Content        json.RawMessage `json:"content"`
	} `json:"responses"`
}

type AzureBatchLookupResponse struct {
	Responses []struct {
		HttpStatusCode int           `json:"httpStatusCode"`
		Content        AzureResource `json:"content"`
	} `json:"responses"`
}

type AzureResourceListResponse struct {
	Value []AzureResource `json:"value"`
}

type AzureResource struct {
	ID           string            `json:"id" pretty:"id"`
	Name         string            `json:"name" pretty:"resource_name"`
	Location     string            `json:"location" pretty:"azure_location"`
	Type         string            `json:"type" pretty:"resource_type"`
	Tags         map[string]string `json:"tags" pretty:"tags"`
	ManagedBy    string            `json:"managedBy" pretty:"managed_by"`
	Subscription string            `pretty:"azure_subscription"`

	// Only read for storage accounts. Any other type may use its own form.
	Kind json.RawMessage `json:"kind"`
	Sku  json.RawMessage `json:"sku"`
}

type APIVersionResponse struct {
	Value []struct {
		ID            string `json:"id"`
		Namespace     string `json:"namespace"`
		ResourceTypes []struct {
			ResourceType string   `json:"resourceType"`
			Locations    []string `json:"locations"`
			APIVersions  []string `json:"apiVersions"`
		} `json:"resourceTypes"`
		RegistrationState string `json:"registrationState"`
	} `json:"value"`
}

type APIVersionData struct {
	Endpoint string
	Date     time.Time
}

type APIVersionMap map[string]string

func latestVersionFrom(apiList []string) string {
	var latest = &APIVersionData{}
	format := "2006-01-02"

	for _, api := range apiList {
		dateStr := apiVersionDate.FindString(api)
		date, err := time.Parse(format, dateStr)
		if err != nil {
			log.Println(err)
			continue
		}

		if latest == nil || latest.Date.Before(date) {
			latest = &APIVersionData{Endpoint: api, Date: date}
		}

	}
	return latest.Endpoint
}

func (r *APIVersionResponse) extractAPIVersions() APIVersionMap {
	var apiVersions = APIVersionMap{}
	for _, val := range r.Value {
		for _, t := range val.ResourceTypes {
			if len(t.APIVersions) == 0 {
				continue
			}
			resourceType := strings.Join([]string{val.Namespace, t.ResourceType}, "/")
			apiVersions[resourceType] = latestVersionFrom(t.APIVersions)
		}
	}
	return apiVersions
}

func (m *APIVersionMap) findBy(resourceType string) string {
	var apiVersion string
	for mType, mVersion := range *m {
		if strings.EqualFold(mType, resourceType) { // 대소문자 무시
			apiVersion = mVersion
			break
		}
	}
	return apiVersion
}

// AzureClient represents our client to talk to the Azure api
type AzureClient struct {
	client               *http.Client
	tokenMu              sync.RWMutex // guards the token and its expiry
	accessToken          string
	accessTokenExpiresOn time.Time
	APIVersions          APIVersionMap
	support              *metricSupport
}

func (ac *AzureClient) token() string {
	ac.tokenMu.RLock()
	defer ac.tokenMu.RUnlock()
	return ac.accessToken
}

// NewAzureClient returns an Azure client to talk the Azure API
func NewAzureClient() *AzureClient {
	return &AzureClient{
		client:               &http.Client{},
		accessToken:          "",
		accessTokenExpiresOn: time.Time{},
		support:              newMetricSupport(),
	}
}

func (ac *AzureClient) getAccessToken() error {
	var resp *http.Response
	var err error
	if len(sc.C.Credentials.ClientID) == 0 {
		log.Printf("Using managed identity")
		target := fmt.Sprintf("http://169.254.169.254/metadata/identity/oauth2/token?resource=%s&api-version=2018-02-01", sc.C.ResourceManagerURL)
		req, reqErr := http.NewRequest("GET", target, nil)
		if reqErr != nil {
			return fmt.Errorf("Error getting token against Azure MSI endpoint: %v", reqErr)
		}
		req.Header.Add("Metadata", "true")
		resp, err = ac.client.Do(req)
	} else {
		target := fmt.Sprintf("%s/%s/oauth2/token", sc.C.ActiveDirectoryAuthorityURL, sc.C.Credentials.TenantID)
		form := url.Values{
			"grant_type":    {"client_credentials"},
			"resource":      {sc.C.ResourceManagerURL},
			"client_id":     {sc.C.Credentials.ClientID},
			"client_secret": {sc.C.Credentials.ClientSecret},
		}
		resp, err = ac.client.PostForm(target, form)
	}
	if err != nil {
		return fmt.Errorf("Error authenticating against Azure API: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		respBytest, _ := ioutil.ReadAll(resp.Body)
		return fmt.Errorf("Did not get status code 200, got: %d with body: %s", resp.StatusCode, string(respBytest))
	}

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("Error reading body of response: %v", err)
	}
	var data map[string]interface{}
	err = json.Unmarshal(body, &data)
	if err != nil {
		return fmt.Errorf("Error unmarshalling response body: %v", err)
	}
	accessToken := data["access_token"].(string)
	expiresOn, err := strconv.ParseInt(data["expires_on"].(string), 10, 64)
	if err != nil {
		return fmt.Errorf("Error ParseInt of expires_on failed: %v", err)
	}
	ac.tokenMu.Lock()
	defer ac.tokenMu.Unlock()
	ac.accessToken, ac.accessTokenExpiresOn = accessToken, time.Unix(expiresOn, 0).UTC()

	return nil
}

// Returns metric definitions for all configured target and resource groups
func (ac *AzureClient) getMetricDefinitions() (map[string]AzureMetricDefinitionResponse, error) {
	definitions := make(map[string]AzureMetricDefinitionResponse)
	for _, target := range sc.C.Targets {
		def, err := ac.getAzureMetricDefinitionResponse(target.Resource, target.MetricNamespace)
		if err != nil {
			return nil, err
		}
		defKey := target.Resource
		if len(target.MetricNamespace) > 0 {
			defKey = fmt.Sprintf("%s (Metric namespace: %s)", defKey, target.MetricNamespace)
		}
		definitions[defKey] = *def
	}

	for _, resourceGroup := range sc.C.ResourceGroups {
		resources, err := ac.filteredListFromResourceGroup(resourceGroup)
		if err != nil {
			return nil, fmt.Errorf("Failed to get resources for resource group %s and resource types %s: %v",
				resourceGroup.ResourceGroup, resourceGroup.ResourceTypes, err)
		}
		for _, resource := range resources {
			def, err := ac.getAzureMetricDefinitionResponse(resource.ID, resourceGroup.MetricNamespace)
			if err != nil {
				return nil, err
			}
			defKey := resource.ID
			if len(resourceGroup.MetricNamespace) > 0 {
				defKey = fmt.Sprintf("%s (Metric namespace: %s)", defKey, resourceGroup.MetricNamespace)
			}
			definitions[defKey] = *def
		}
	}
	return definitions, nil
}

// Returns metric namespaces for all configured target and resource groups.
func (ac *AzureClient) getMetricNamespaces() (map[string]MetricNamespaceCollectionResponse, error) {
	namespaces := make(map[string]MetricNamespaceCollectionResponse)
	for _, target := range sc.C.Targets {
		namespaceCollection, err := ac.getMetricNamespaceCollectionResponse(target.Resource)
		if err != nil {
			return nil, err
		}
		namespaces[target.Resource] = *namespaceCollection
	}

	for _, resourceGroup := range sc.C.ResourceGroups {
		resources, err := ac.filteredListFromResourceGroup(resourceGroup)
		if err != nil {
			return nil, fmt.Errorf("Failed to get resources for resource group %s and resource types %s: %v",
				resourceGroup.ResourceGroup, resourceGroup.ResourceTypes, err)
		}
		for _, resource := range resources {
			namespaceCollection, err := ac.getMetricNamespaceCollectionResponse(resource.ID)
			if err != nil {
				return nil, err
			}
			namespaces[resource.ID] = *namespaceCollection
		}
	}
	return namespaces, nil
}

// Returns AzureMetricDefinitionResponse for a given resource
func (ac *AzureClient) getAzureMetricDefinitionResponse(resource string, metricNamespace string) (*AzureMetricDefinitionResponse, error) {
	apiVersion := "2018-01-01"

	metricsResource := fmt.Sprintf("subscriptions/%s%s", sc.C.Credentials.SubscriptionID, resource)
	metricsTarget := fmt.Sprintf("%s/%s/providers/microsoft.insights/metricDefinitions?api-version=%s", sc.C.ResourceManagerURL, metricsResource, apiVersion)
	if metricNamespace != "" {
		metricsTarget = fmt.Sprintf("%s&metricnamespace=%s", metricsTarget, url.QueryEscape(metricNamespace))
	}

	req, err := http.NewRequest("GET", metricsTarget, nil)
	if err != nil {
		return nil, fmt.Errorf("Error creating HTTP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+ac.token())
	resp, err := ac.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Error: %v", err)
	}
	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("Error reading body of response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Error: %v", string(body))
	}

	def := &AzureMetricDefinitionResponse{}
	err = json.Unmarshal(body, def)
	if err != nil {
		return nil, fmt.Errorf("Error unmarshalling response body: %v", err)
	}
	return def, nil
}

// Returns MetricNamespaceCollectionResponse for a given resource
func (ac *AzureClient) getMetricNamespaceCollectionResponse(resource string) (*MetricNamespaceCollectionResponse, error) {
	apiVersion := "2017-12-01-preview"

	nsResource := fmt.Sprintf("subscriptions/%s%s", sc.C.Credentials.SubscriptionID, resource)
	nsTarget := fmt.Sprintf("%s/%s/providers/microsoft.insights/metricNamespaces?api-version=%s", sc.C.ResourceManagerURL, nsResource, apiVersion)
	req, err := http.NewRequest("GET", nsTarget, nil)
	if err != nil {
		return nil, fmt.Errorf("Error creating HTTP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+ac.token())
	resp, err := ac.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Error: %v", err)
	}
	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("Error reading body of response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Error: %v", string(body))
	}

	namespaceCollection := &MetricNamespaceCollectionResponse{}
	err = json.Unmarshal(body, namespaceCollection)
	if err != nil {
		return nil, fmt.Errorf("Error unmarshalling response body: %v", err)
	}
	return namespaceCollection, nil
}

// Returns resource list resolved and filtered from resource_groups configuration
func (ac *AzureClient) filteredListFromResourceGroup(resourceGroup config.ResourceGroup) ([]AzureResource, error) {
	resources, err := ac.listFromResourceGroup(resourceGroup.ResourceGroup, resourceGroup.ResourceTypes)
	if err != nil {
		return nil, err
	}
	filteredResources := ac.filterResources(resources, resourceGroup)

	return filteredResources, nil
}

// Returns resource list filtered by tag name and tag value
func (ac *AzureClient) filteredListByTag(resourceTag config.ResourceTag, resourcesMap map[string][]byte) ([]AzureResource, error) {
	resources, err := ac.listByTag(resourceTag.ResourceTagName, resourceTag.ResourceTagValue, resourceTag.ResourceTypes, resourcesMap)
	if err != nil {
		return nil, err
	}
	return resources, nil
}

// Returns all resources for given resource group and types
func (ac *AzureClient) listFromResourceGroup(resourceGroup string, resourceTypes []string) ([]AzureResource, error) {
	apiVersion := "2018-02-01"

	var filterTypesElements []string
	for _, filterType := range listedTypes(resourceTypes) {
		filterTypesElements = append(filterTypesElements, fmt.Sprintf("resourcetype eq '%s'", filterType))
	}
	filterTypes := url.QueryEscape(strings.Join(filterTypesElements, " or "))
	subscription := fmt.Sprintf("subscriptions/%s", sc.C.Credentials.SubscriptionID)
	resourcesEndpoint := fmt.Sprintf("%s/%s/resourceGroups/%s/resources?api-version=%s&$filter=%s", sc.C.ResourceManagerURL, subscription, resourceGroup, apiVersion, filterTypes)

	body, err := getAzureMonitorResponse(resourcesEndpoint)
	if err != nil {
		return nil, err
	}

	var data AzureResourceListResponse
	err = json.Unmarshal(body, &data)
	if err != nil {
		return nil, fmt.Errorf("Error unmarshalling response body: %v", err)
	}
	return expandStorageServices(data.extendResources(), resourceTypes), nil
}

// Returns all resource with the given couple tagname, tagvalue
func (ac *AzureClient) listByTag(tagName string, tagValue string, types []string, resourcesMap map[string][]byte) ([]AzureResource, error) {
	apiVersion := "2018-05-01"
	securedTagName := secureString(tagName)
	securedTagValue := secureString(tagValue)
	filterTypes := url.QueryEscape(fmt.Sprintf("tagName eq '%s' and tagValue eq '%s'", securedTagName, securedTagValue))
	subscription := fmt.Sprintf("subscriptions/%s", sc.C.Credentials.SubscriptionID)
	resourcesEndpoint := fmt.Sprintf("%s/%s/resources?api-version=%s&$filter=%s", sc.C.ResourceManagerURL, subscription, apiVersion, filterTypes)

	body, ok := resourcesMap[resourcesEndpoint]
	if !ok {
		var err error
		body, err = getAzureMonitorResponse(resourcesEndpoint)
		if err != nil {
			return nil, err
		}
		resourcesMap[resourcesEndpoint] = body
	}

	var data AzureResourceListResponse
	err := json.Unmarshal(body, &data)
	if err != nil {
		return nil, fmt.Errorf("Error unmarshalling response body: %v", err)
	}

	if len(types) > 0 {
		data.Value = data.filterTypesInResourceList(listedTypes(types))
	}
	return expandStorageServices(data.extendResources(), types), nil
}

func (ac *AzureClient) listAPIVersions() error {
	apiVersion := "2021-04-01"
	var versionResponse APIVersionResponse

	subscription := fmt.Sprintf("subscriptions/%s", sc.C.Credentials.SubscriptionID)
	resourcesEndpoint := fmt.Sprintf("%s/%s/providers?api-version=%s", sc.C.ResourceManagerURL, subscription, apiVersion)

	body, err := getAzureMonitorResponse(resourcesEndpoint)
	if err != nil {
		return err
	}

	err = json.Unmarshal(body, &versionResponse)
	if err != nil {
		return fmt.Errorf("Error unmarshalling response body: %v", err)
	}

	ac.APIVersions = versionResponse.extractAPIVersions()
	return nil
}

func (response *AzureResourceListResponse) filterTypesInResourceList(types []string) []AzureResource {
	typesMap := make(map[string]struct{})
	for _, resourceType := range types {
		typesMap[resourceType] = struct{}{}
	}
	var filteredResources []AzureResource
	for _, resource := range response.Value {
		if _, typeExist := typesMap[resource.Type]; typeExist {
			filteredResources = append(filteredResources, resource)
		}
	}
	return filteredResources
}

func secureString(value string) string {
	securedValue := strings.Replace(value, "'", "\\'", -1)
	return securedValue
}

func getAzureMonitorResponse(azureManagementEndpoint string) ([]byte, error) {
	req, err := http.NewRequest("GET", azureManagementEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("Error creating HTTP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+ac.token())
	resp, err := ac.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Error: %v", err)
	}
	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Unable to query API with status code: %d and with body: %s", resp.StatusCode, body)
	}

	if err != nil {
		return nil, fmt.Errorf("Error reading body of response: %v", err)
	}
	return body, err
}

func (ar *AzureResourceListResponse) extendResources() []AzureResource {
	subscription := fmt.Sprintf("subscriptions/%s", sc.C.Credentials.SubscriptionID)
	var subscriptionPrefixLen = len(subscription) + 1

	for i, val := range ar.Value {
		ar.Value[i].ID = val.ID[subscriptionPrefixLen:]
		ar.Value[i].Subscription = sc.C.Credentials.SubscriptionID
	}
	return ar.Value
}

// Returns a filtered resource list based on a given resource list and regular expressions from the configuration
func (ac *AzureClient) filterResources(resources []AzureResource, resourceGroup config.ResourceGroup) []AzureResource {
	filteredResources := []AzureResource{}

	for _, resource := range resources {
		if len(resourceGroup.ResourceNameIncludeRe) != 0 {
			include := false
			for _, rx := range resourceGroup.ResourceNameIncludeRe {
				if rx.MatchString(resource.Name) {
					include = true
					break
				}
			}
			if !include {
				continue
			}
		}

		exclude := false
		for _, rx := range resourceGroup.ResourceNameExcludeRe {
			if rx.MatchString(resource.Name) {
				exclude = true
				break
			}
		}

		if exclude {
			continue
		}
		filteredResources = append(filteredResources, resource)
	}
	return filteredResources
}

func (ac *AzureClient) refreshAccessToken() error {
	now := time.Now().UTC()
	ac.tokenMu.RLock()
	refreshAt := ac.accessTokenExpiresOn.Add(-10 * time.Minute)
	ac.tokenMu.RUnlock()

	if now.After(refreshAt) {
		err := ac.getAccessToken()
		if err != nil {
			return fmt.Errorf("Error refreshing access token: %v", err)
		}
	}
	return nil
}

type batchBody struct {
	Requests []batchRequest `json:"requests"`
}

type batchRequest struct {
	RelativeURL string `json:"relativeUrl"`
	Method      string `json:"httpMethod"`
}

func resourceURLFrom(resource string, metricNamespace string, metricNames string, aggregations []string, dimensions []string, top int) string {
	return metricRequestURL(resource, metricNamespace, metricNames, aggregations, dimensions, top, "")
}

func metricsPath(resource string) string {
	return fmt.Sprintf("/subscriptions/%s%s/providers/microsoft.insights/metrics", sc.C.Credentials.SubscriptionID, resource)
}

// metricRequestURL returns the URL of a metrics request. Without a time grain
// Azure uses one minute.
func metricRequestURL(resource string, metricNamespace string, metricNames string, aggregations []string, dimensions []string, top int, grain string) string {
	apiVersion := "2018-01-01"
	if len(dimensions) > 0 {
		// Multi-dimensional metric values need 2019-07-01 or later. Requests
		// without dimensions keep the version they have always used.
		apiVersion = "2019-07-01"
	}

	endTime, startTime := metricTimes(grain)

	values := url.Values{}
	if metricNames != "" {
		values.Add("metricnames", metricNames)
	}
	if metricNamespace != "" {
		values.Add("metricnamespace", metricNamespace)
	}
	filtered := filterAggregations(aggregations)
	values.Add("aggregation", strings.Join(filtered, ","))
	values.Add("timespan", fmt.Sprintf("%s/%s", startTime, endTime))
	if grain != "" {
		values.Add("interval", grain)
	}
	values.Add("api-version", apiVersion)
	if len(dimensions) > 0 {
		// "<dimension> eq '*'" returns one time series per dimension value.
		clauses := make([]string, 0, len(dimensions))
		for _, d := range dimensions {
			clauses = append(clauses, fmt.Sprintf("%s eq '*'", d))
		}
		values.Add("$filter", strings.Join(clauses, " and "))
		// Without top, Azure returns at most 10 time series per metric.
		if top > 0 {
			values.Add("top", strconv.Itoa(top))
		}
	}

	url := url.URL{
		Path:     metricsPath(resource),
		RawQuery: values.Encode(),
	}
	return url.String()
}

// Diagnostics are untrusted response data. Redact before truncating so that a
// credential crossing the byte limit cannot leak its prefix.
var diagnosticHeader = regexp.MustCompile(`(?im)(authorization|proxy-authorization|cookie|set-cookie|x-[a-z0-9-]+)\s*:\s*[^\r\n]*`)
var diagnosticSecret = regexp.MustCompile(`(?i)(["']?(?:access[_-]?token|refresh[_-]?token|client[_-]?secret|password|api[_-]?key|sig|signature|token|secret)["']?\s*[:=]\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^&\s,;}]+)`)
var diagnosticUserinfo = regexp.MustCompile(`(https?://)[^/\s@]+@`)

func redactDiagnosticText(text string) string {
	// Decode percent escapes before matching credentials in URLs or messages.
	if decoded, err := url.PathUnescape(text); err == nil {
		text = decoded
	}
	text = diagnosticHeader.ReplaceAllString(text, "$1: [REDACTED]")
	text = diagnosticSecret.ReplaceAllString(text, "${1}[REDACTED]")
	text = diagnosticUserinfo.ReplaceAllString(text, "${1}[REDACTED]@")
	for _, secret := range []string{ac.token(), sc.C.Credentials.ClientSecret} {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, text)
}

func sensitiveDiagnosticKey(key string) bool {
	normalized := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(key))
	switch normalized {
	case "headers", "authorization", "proxyauthorization", "cookie", "setcookie", "accesstoken", "refreshtoken", "clientsecret", "password", "apikey", "sig", "signature", "token", "secret":
		return true
	}
	return strings.HasPrefix(strings.ToLower(key), "x-")
}

// Walk valid JSON in wire order, retaining whitespace and unaffected bytes.
// Decoder offsets let us replace complete sensitive values (including headers)
// without reordering the body or interpreting escaped quotes as delimiters.
func redactDiagnosticJSON(text string) string {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var out strings.Builder
	var copied int64
	replace := func(start, end int64, replacement string) {
		out.WriteString(text[copied:start])
		out.WriteString(replacement)
		copied = end
	}
	var walk func()
	walk = func() {
		token, _ := decoder.Token() // The caller has already validated the JSON.
		end := decoder.InputOffset()
		switch value := token.(type) {
		case string:
			redacted := redactDiagnosticText(value)
			if redacted != value {
				// Locate the opening quote, accounting for escaped quotes.
				start := end - 2
				for start >= copied {
					if text[start] == '"' {
						backslashes := 0
						for i := start - 1; i >= copied && text[i] == '\\'; i-- {
							backslashes++
						}
						if backslashes%2 == 0 {
							break
						}
					}
					start--
				}
				encoded, _ := json.Marshal(redacted)
				replace(start, end, string(encoded))
			}
		case json.Delim:
			for decoder.More() {
				if value == '{' {
					key, _ := decoder.Token()
					if sensitiveDiagnosticKey(key.(string)) {
						start := decoder.InputOffset()
						for text[start] == ':' || unicode.IsSpace(rune(text[start])) {
							start++
						}
						var raw json.RawMessage
						_ = decoder.Decode(&raw)
						replace(start, decoder.InputOffset(), `"[REDACTED]"`)
						continue
					}
				}
				walk()
			}
			_, _ = decoder.Token()
		}
	}
	walk()
	out.WriteString(text[copied:])
	return out.String()
}

func diagnosticText(text string) string {
	if json.Valid([]byte(text)) {
		text = redactDiagnosticJSON(text)
	} else {
		text = redactDiagnosticText(text)
	}
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, text)
	const limit = 1000
	if len(text) > limit {
		text = text[:limit]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}

// A nil body with no error means the rejected batch was logged and should be
// skipped; transport/read/JSON errors retain their existing scrape semantics.
func (ac *AzureClient) getBatchResponseBody(urls []string) ([]byte, error) {

	rmBaseURL := sc.C.ResourceManagerURL
	if !strings.HasSuffix(sc.C.ResourceManagerURL, "/") {
		rmBaseURL += "/"
	}

	apiURL := fmt.Sprintf("%sbatch?api-version=2017-03-01", rmBaseURL)

	batch := batchBody{}
	for _, u := range urls {
		batch.Requests = append(batch.Requests, batchRequest{
			RelativeURL: u,
			Method:      "GET",
		})
	}

	batchJSON, err := json.Marshal(batch)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(batchJSON))
	if err != nil {
		return nil, fmt.Errorf("Error creating HTTP request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ac.token())

	resp, err := ac.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Error: %v", err)
	}
	defer resp.Body.Close()

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		log.Printf("Azure batch failed: status=%d requests=%d body=%s", resp.StatusCode, len(urls), diagnosticText(string(body)))
		return nil, nil
	}
	var envelope struct {
		Responses []json.RawMessage `json:"responses"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	if len(envelope.Responses) != len(urls) {
		log.Printf("Azure batch response count mismatch: status=%d requests=%d responses=%d body=%s", resp.StatusCode, len(urls), len(envelope.Responses), diagnosticText(string(body)))
		return nil, nil
	}
	return body, nil
}
