package collector

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	metricPrefix = "jsonmetric_"
	maxBodyBytes = 10 << 20

	// DefaultHealthyRegex matches the healthy values of common health-check
	// formats: plain OK, Spring (UP), .NET (Healthy, Degraded) and IETF (pass,
	// warn). Degraded and warn mean working with concerns, not failed.
	DefaultHealthyRegex = "^(?i:ok|up|pass|warn|healthy|degraded|success|true)$"
)

// Options controls how a JSON response is turned into metrics.
type Options struct {
	// Healthy matches string values that count as healthy.
	Healthy *regexp.Regexp
	// StatusKeys name the field that makes an object a health check.
	StatusKeys []string
	// MessageKeys name the fields, as dotted paths, that hold the failure reason.
	MessageKeys []string
	// ErrorText enables jsonmetric_services_error.
	ErrorText bool
	// ErrorTextMaxLen caps the error text, in runes.
	ErrorTextMaxLen int
}

var (
	invalidNameChars = regexp.MustCompile(`[^a-zA-Z0-9]+`)
	ansiEscapes      = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
)

// JsonCollector collects metrics from JSON endpoints.
// It implements prometheus.Collector interface.
type JsonCollector struct {
	ctx      context.Context
	endpoint string
	opts     Options
	client   *http.Client
	seen     map[string]struct{}
}

// NewClient creates the HTTP client shared by all collectors, so connections
// are reused between scrapes. Redirects are refused unless allowed matches them.
func NewClient(insecureTLS bool, allowed *regexp.Regexp) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if insecureTLS {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if allowed != nil && !allowed.MatchString(req.URL.String()) {
				return fmt.Errorf("redirect to %s is not allowed", req.URL)
			}
			return nil
		},
	}
}

// NewJsonCollector creates a JsonCollector for a single scrape of endpoint.
// The request to endpoint is cancelled when ctx is done.
func NewJsonCollector(ctx context.Context, endpoint string, opts Options, client *http.Client) *JsonCollector {
	return &JsonCollector{
		ctx:      ctx,
		endpoint: endpoint,
		opts:     opts,
		client:   client,
		seen:     make(map[string]struct{}),
	}
}

// Describe sends the super-set of all possible descriptors of metrics collected
// by this Collector and sends it to the provided channel.
func (jc *JsonCollector) Describe(ch chan<- *prometheus.Desc) {
	// Intentionally left empty because all metrics are dynamic
	// and are described during the Collect phase.
}

// Collect collects metrics from the JSON endpoint.
func (jc *JsonCollector) Collect(ch chan<- prometheus.Metric) {
	urlLabel := prometheus.Labels{"url": jc.endpoint}

	start := time.Now()
	response, err := jc.get()
	jc.emit(ch, "probe_http_duration_seconds", "Duration of HTTP request in seconds", urlLabel, time.Since(start).Seconds())
	if err != nil {
		jc.fail(ch, err)
		return
	}
	defer response.Body.Close()

	jc.emit(ch, "probe_http_status_code", "HTTP status code returned by the target", urlLabel, float64(response.StatusCode))
	if response.StatusCode != http.StatusOK {
		jc.fail(ch, fmt.Errorf("unexpected status code %d", response.StatusCode))
		// Health endpoints answer 503 with the failed checks in the body; other
		// codes usually carry an API error, which is not a check.
		if response.StatusCode == http.StatusServiceUnavailable {
			if jsonData, err := readJSON(response.Body); err == nil {
				jc.parse(jsonData, ch, "")
			}
		}
		return
	}

	jsonData, err := readJSON(response.Body)
	if err != nil {
		jc.fail(ch, err)
		return
	}

	jc.emit(ch, "probe_success", "Indicates whether the probe succeeded", urlLabel, 1)
	jc.parse(jsonData, ch, "")
}

func (jc *JsonCollector) get() (*http.Response, error) {
	request, err := http.NewRequestWithContext(jc.ctx, http.MethodGet, jc.endpoint, nil)
	if err != nil {
		return nil, err
	}
	return jc.client.Do(request)
}

func readJSON(body io.Reader) (any, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBodyBytes {
		return nil, fmt.Errorf("response is larger than %d bytes", maxBodyBytes)
	}
	var jsonData any
	if err := json.Unmarshal(data, &jsonData); err != nil {
		return nil, err
	}
	return jsonData, nil
}

// fail logs why the probe failed and emits probe_success=0.
func (jc *JsonCollector) fail(ch chan<- prometheus.Metric, err error) {
	slog.Warn("Probe failed", "target", jc.endpoint, "error", err)
	jc.emit(ch, "probe_success", "Indicates whether the probe succeeded", prometheus.Labels{"url": jc.endpoint}, 0)
}

// emit sends one gauge. JSON keys are not trusted: a metric that is invalid or
// that repeats an earlier one after name cleanup is skipped, because the
// registry would otherwise fail the whole scrape.
func (jc *JsonCollector) emit(ch chan<- prometheus.Metric, name, help string, labels prometheus.Labels, val float64) bool {
	desc := prometheus.NewDesc(name, help, nil, labels)
	if _, duplicate := jc.seen[desc.String()]; duplicate {
		return false
	}
	metric, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, val)
	if err != nil {
		slog.Warn("Skipping invalid metric", "target", jc.endpoint, "metric", name, "error", err)
		return false
	}
	jc.seen[desc.String()] = struct{}{}
	ch <- metric
	return true
}

func (jc *JsonCollector) parse(data any, ch chan<- prometheus.Metric, prefix string) {
	switch v := data.(type) {
	case map[string]any:
		for key, val := range v {
			name := joinName(prefix, key)
			if svcMap, isMap := val.(map[string]any); isMap {
				if !jc.parseCheckObject(prefix, key, svcMap, ch) {
					jc.extractServiceMetrics(name, svcMap, ch)
				}
				continue
			}
			jc.parse(val, ch, name)
		}
	case string:
		jc.parseEntry(prefix, v, ch)
	case float64:
		jc.parseEntry(prefix, v, ch)
	case bool:
		jc.parseEntry(prefix, boolToFloat(v), ch)
	case []any:
		for i, item := range v {
			jc.parse(item, ch, joinName(prefix, strconv.Itoa(i)))
		}
	}
}

// extractServiceMetrics treats strings and booleans in serviceData as service
// health, as well as objects that carry a status field (Spring, .NET) and
// arrays of them (IETF health+json). Everything else is an ordinary metric.
func (jc *JsonCollector) extractServiceMetrics(prefix string, serviceData map[string]any, ch chan<- prometheus.Metric) {
	for service, value := range serviceData {
		switch v := value.(type) {
		case string:
			jc.parseServiceMetric(prefix, service, v, v, ch)
		case bool:
			jc.parseServiceMetric(prefix, service, v, "", ch)
		case map[string]any:
			if !jc.parseCheckObject(prefix, service, v, ch) {
				jc.parse(map[string]any{service: v}, ch, prefix)
			}
		case []any:
			jc.parseCheckArray(prefix, service, v, ch)
		default:
			jc.parse(map[string]any{service: value}, ch, prefix)
		}
	}
}

// parseCheckArray treats each object with a status field as a check, named
// after key, or key[i] when the array holds more than one element.
func (jc *JsonCollector) parseCheckArray(prefix, key string, items []any, ch chan<- prometheus.Metric) {
	for i, item := range items {
		name := key
		if len(items) > 1 {
			name = fmt.Sprintf("%s[%d]", key, i)
		}
		if obj, isMap := item.(map[string]any); isMap && jc.parseCheckObject(prefix, name, obj, ch) {
			continue
		}
		jc.parse(item, ch, joinName(joinName(prefix, key), strconv.Itoa(i)))
	}
}

// parseCheckObject reports obj as a check when it has a status field, and
// returns false otherwise. Nested objects of checks, such as Spring's
// composite components, are reported as checks of their own.
func (jc *JsonCollector) parseCheckObject(prefix, service string, obj map[string]any, ch chan<- prometheus.Metric) bool {
	status, found := jc.checkStatus(obj)
	if !found {
		return false
	}
	text, _ := status.(string)
	for _, path := range jc.opts.MessageKeys {
		if message, found := lookupString(obj, path); found && message != "" {
			text = message
			break
		}
	}
	name := joinName(prefix, service)
	jc.parseServiceMetric(prefix, service, status, text, ch)
	jc.parseNumbers(name, obj, ch)
	for key, val := range obj {
		if nested, isMap := val.(map[string]any); isMap && jc.holdsChecks(nested) {
			jc.extractServiceMetrics(joinName(name, key), nested, ch)
		}
	}
	return true
}

// checkStatus returns the value of the first of StatusKeys in obj that holds
// a string or a boolean.
func (jc *JsonCollector) checkStatus(obj map[string]any) (any, bool) {
	for _, key := range jc.opts.StatusKeys {
		switch status := obj[key].(type) {
		case string, bool:
			return status, true
		}
	}
	return nil, false
}

// holdsChecks reports whether any value of obj is a check object.
func (jc *JsonCollector) holdsChecks(obj map[string]any) bool {
	for _, val := range obj {
		if nested, isMap := val.(map[string]any); isMap {
			if _, found := jc.checkStatus(nested); found {
				return true
			}
		}
	}
	return false
}

// parseNumbers reports the numbers inside a check object as ordinary gauges.
// Strings and booleans are skipped, so a message field does not become a
// second check.
func (jc *JsonCollector) parseNumbers(prefix string, data any, ch chan<- prometheus.Metric) {
	switch v := data.(type) {
	case map[string]any:
		for key, val := range v {
			jc.parseNumbers(joinName(prefix, key), val, ch)
		}
	case []any:
		for i, item := range v {
			jc.parseNumbers(joinName(prefix, strconv.Itoa(i)), item, ch)
		}
	case float64:
		jc.parseEntry(prefix, v, ch)
	}
}

// lookupString follows a dotted path such as details.error, where a number
// indexes an array (errors.0.message), and returns the value only if it is a
// string.
func lookupString(obj map[string]any, path string) (string, bool) {
	var current any = obj
	for _, part := range strings.Split(path, ".") {
		switch v := current.(type) {
		case map[string]any:
			current = v[part]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(v) {
				return "", false
			}
			current = v[i]
		default:
			return "", false
		}
	}
	value, isString := current.(string)
	return value, isString
}

func (jc *JsonCollector) parseServiceMetric(prefix, service string, status any, text string, ch chan<- prometheus.Metric) {
	var val float64
	switch s := status.(type) {
	case string:
		val = boolToFloat(jc.opts.Healthy.MatchString(s))
	case bool:
		val = boolToFloat(s)
	}

	labels := prometheus.Labels{"service": service, "category": prefix, "url": jc.endpoint}
	// A check skipped as a duplicate must not lend its error to the one kept.
	if !jc.emit(ch, metricPrefix+"services", "Service health status", labels, val) {
		return
	}
	if val != 0 || !jc.opts.ErrorText {
		return
	}
	if text = cleanErrorText(text, jc.opts.ErrorTextMaxLen); text == "" {
		return
	}
	labels["text"] = text
	jc.emit(ch, metricPrefix+"services_error", "Failure reason of an unhealthy service check", labels, 1)
}

// cleanErrorText makes text safe and bounded for a label: valid UTF-8, one
// line, no control characters or ANSI colour codes, at most maxLen runes.
func cleanErrorText(text string, maxLen int) string {
	text = ansiEscapes.ReplaceAllString(strings.ToValidUTF8(text, "\uFFFD"), "")
	text = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > maxLen {
		text = string(runes[:maxLen])
	}
	return text
}

func (jc *JsonCollector) parseEntry(metadata string, value any, ch chan<- prometheus.Metric) {
	var val float64
	labels := prometheus.Labels{"url": jc.endpoint}
	switch v := value.(type) {
	case string:
		// Only healthy values become a label: free text such as a timestamp
		// would create a new time series on every scrape.
		if jc.opts.Healthy.MatchString(v) {
			val = 1
			labels["text"] = v
		}
	case float64:
		val = v
	}

	jc.emit(ch, correctMetricName(metricPrefix+metadata), "Parsed JSON metric", labels, val)
}

func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func joinName(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "_" + name
}

func correctMetricName(name string) string {
	return strings.Trim(invalidNameChars.ReplaceAllString(name, "_"), "_")
}
