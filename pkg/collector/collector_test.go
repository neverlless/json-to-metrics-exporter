package collector

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func testOptions() Options {
	return Options{
		Healthy:         regexp.MustCompile(DefaultHealthyRegex),
		StatusKeys:      []string{"status", "state"},
		MessageKeys:     []string{"error", "output", "message", "description", "details.error"},
		ErrorText:       true,
		ErrorTextMaxLen: 200,
	}
}

func newTestCollector(endpoint string, client *http.Client) *JsonCollector {
	return NewJsonCollector(context.Background(), endpoint, testOptions(), client)
}

// scrape serves body with status from a test target and gathers through a real
// registry, because the registry is what rejects duplicate and invalid metrics.
func scrape(t *testing.T, status int, body string) map[string]*dto.MetricFamily {
	t.Helper()
	return scrapeWith(t, testOptions(), status, body)
}

func scrapeWith(t *testing.T, opts Options, status int, body string) map[string]*dto.MetricFamily {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer server.Close()

	registry := prometheus.NewRegistry()
	registry.MustRegister(NewJsonCollector(context.Background(), server.URL, opts, NewClient(false, nil)))

	metricFamilies, err := registry.Gather()
	if err != nil {
		t.Fatalf("Failed to gather metrics: %v", err)
	}

	families := make(map[string]*dto.MetricFamily, len(metricFamilies))
	for _, mf := range metricFamilies {
		families[mf.GetName()] = mf
	}
	return families
}

func gaugeValue(t *testing.T, families map[string]*dto.MetricFamily, name string) float64 {
	t.Helper()

	mf, found := families[name]
	if !found {
		t.Fatalf("%s metric not found in %v", name, metricNames(families))
	}
	return mf.GetMetric()[0].GetGauge().GetValue()
}

func metricNames(families map[string]*dto.MetricFamily) []string {
	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	return names
}

func serviceValues(families map[string]*dto.MetricFamily) map[string]float64 {
	values := make(map[string]float64)
	for _, metric := range families["jsonmetric_services"].GetMetric() {
		for _, label := range metric.GetLabel() {
			if label.GetName() == "service" {
				values[label.GetValue()] = metric.GetGauge().GetValue()
			}
		}
	}
	return values
}

func labelValue(metric *dto.Metric, name string) (string, bool) {
	for _, label := range metric.GetLabel() {
		if label.GetName() == name {
			return label.GetValue(), true
		}
	}
	return "", false
}

func TestCollect_Success(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"status":"OK","count":42}`)

	if got := gaugeValue(t, families, "probe_success"); got != 1 {
		t.Errorf("Expected probe_success to be 1, got %v", got)
	}
	if got := gaugeValue(t, families, "probe_http_status_code"); got != 200 {
		t.Errorf("Expected probe_http_status_code to be 200, got %v", got)
	}
	if got := gaugeValue(t, families, "jsonmetric_status"); got != 1 {
		t.Errorf("Expected jsonmetric_status to be 1, got %v", got)
	}
	if got := gaugeValue(t, families, "jsonmetric_count"); got != 42 {
		t.Errorf("Expected jsonmetric_count to be 42, got %v", got)
	}
	gaugeValue(t, families, "probe_http_duration_seconds")
}

func TestCollect_ProbeFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"server error", http.StatusInternalServerError, "Internal Server Error"},
		{"not found", http.StatusNotFound, "nope"},
		{"not JSON", http.StatusOK, "<html>not json"},
		{"too large", http.StatusOK, `"` + strings.Repeat("a", maxBodyBytes) + `"`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			families := scrape(t, test.status, test.body)

			if got := gaugeValue(t, families, "probe_success"); got != 0 {
				t.Errorf("Expected probe_success to be 0, got %v", got)
			}
			if got := gaugeValue(t, families, "probe_http_status_code"); got != float64(test.status) {
				t.Errorf("Expected probe_http_status_code to be %d, got %v", test.status, got)
			}
			for name := range families {
				if strings.HasPrefix(name, "jsonmetric_") {
					t.Errorf("Expected no JSON metrics, got %s", name)
				}
			}
		})
	}
}

func TestCollect_UnreachableTarget(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	endpoint := server.URL
	server.Close()

	registry := prometheus.NewRegistry()
	registry.MustRegister(newTestCollector(endpoint, NewClient(false, nil)))

	metricFamilies, err := registry.Gather()
	if err != nil {
		t.Fatalf("Failed to gather metrics: %v", err)
	}

	families := make(map[string]*dto.MetricFamily, len(metricFamilies))
	for _, mf := range metricFamilies {
		families[mf.GetName()] = mf
	}
	if got := gaugeValue(t, families, "probe_success"); got != 0 {
		t.Errorf("Expected probe_success to be 0, got %v", got)
	}
}

func TestCollect_InvalidKeysDoNotPanic(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"my-key":"OK","a.b":1,"with space":2,"пинг":3}`)

	if got := gaugeValue(t, families, "jsonmetric_my_key"); got != 1 {
		t.Errorf("Expected jsonmetric_my_key to be 1, got %v", got)
	}
	if got := gaugeValue(t, families, "jsonmetric_a_b"); got != 1 {
		t.Errorf("Expected jsonmetric_a_b to be 1, got %v", got)
	}
	gaugeValue(t, families, "jsonmetric_with_space")
}

func TestCollect_KeysThatCollideAfterCleanup(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"a-b":1,"a.b":2,"a_b":3}`)

	if got := len(families["jsonmetric_a_b"].GetMetric()); got != 1 {
		t.Errorf("Expected one jsonmetric_a_b metric, got %d", got)
	}
}

func TestCollect_ServiceValues(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"checks":{
		"postgres":"OK","redis":"down","up":true,"off":false,
		"latency":12,"deep":{"inner":{"x":"OK"}},"none":null
	}}`)

	services := serviceValues(families)
	expected := map[string]float64{"postgres": 1, "redis": 0, "up": 1, "off": 0}
	if len(services) != len(expected)+1 {
		t.Errorf("Unexpected services: %v", services)
	}
	for service, value := range expected {
		if got, found := services[service]; !found || got != value {
			t.Errorf("Expected %s to be %v, got %v (found=%v)", service, value, got, found)
		}
	}

	if got := gaugeValue(t, families, "jsonmetric_checks_latency"); got != 12 {
		t.Errorf("Expected jsonmetric_checks_latency to be 12, got %v", got)
	}
	if got, found := services["x"]; !found || got != 1 {
		t.Errorf("Expected nested service x to be 1, got %v (found=%v)", got, found)
	}
}

func TestCollect_Arrays(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"items":[1,{"size":2}]}`)

	if got := gaugeValue(t, families, "jsonmetric_items_0"); got != 1 {
		t.Errorf("Expected jsonmetric_items_0 to be 1, got %v", got)
	}
	if got := gaugeValue(t, families, "jsonmetric_items_1_size"); got != 2 {
		t.Errorf("Expected jsonmetric_items_1_size to be 2, got %v", got)
	}
}

func TestCollect_TextLabelOnlyForHealthyValues(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"status":"OK","now":"2026-10-30T10:00:00Z"}`)

	if text, _ := labelValue(families["jsonmetric_status"].GetMetric()[0], "text"); text != "OK" {
		t.Errorf("Expected text label OK, got %q", text)
	}
	if text, found := labelValue(families["jsonmetric_now"].GetMetric()[0], "text"); found {
		t.Errorf("Expected no text label on free text, got %q", text)
	}
}

func TestSharedClientReusesConnections(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"OK"}`))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	client := NewClient(false, nil)
	defer client.CloseIdleConnections()

	for range 5 {
		registry := prometheus.NewRegistry()
		registry.MustRegister(newTestCollector(server.URL, client))
		if _, err := registry.Gather(); err != nil {
			t.Fatalf("Failed to gather metrics: %v", err)
		}
	}

	if got := connections.Load(); got != 1 {
		t.Errorf("Expected 1 connection across scrapes, got %d", got)
	}
}

func TestCollect_RespectsContext(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	registry := prometheus.NewRegistry()
	registry.MustRegister(NewJsonCollector(ctx, server.URL, testOptions(), NewClient(false, nil)))

	metricFamilies, err := registry.Gather()
	if err != nil {
		t.Fatalf("Failed to gather metrics: %v", err)
	}
	for _, mf := range metricFamilies {
		if mf.GetName() == "probe_http_status_code" {
			t.Error("Expected no request to be made with a cancelled context")
		}
	}
}

func TestNewClient_TLSVerification(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	}))
	defer server.Close()

	if response, err := NewClient(false, nil).Get(server.URL); err == nil {
		response.Body.Close()
		t.Error("Expected self-signed certificate to be rejected by default")
	}

	response, err := NewClient(true, nil).Get(server.URL)
	if err != nil {
		t.Fatalf("Expected insecure client to accept the certificate: %v", err)
	}
	response.Body.Close()
}

func TestCorrectMetricName(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"test-metric", "test_metric"},
		{"test.metric", "test_metric"},
		{"test metric", "test_metric"},
		{"test__metric_", "test_metric"},
		{"123-abc", "123_abc"},
		{"-leading", "leading"},
	}

	for _, test := range tests {
		if result := correctMetricName(test.input); result != test.expected {
			t.Errorf("For input %s, expected %s but got %s", test.input, test.expected, result)
		}
	}
}

// errorTexts maps service to the text label of its jsonmetric_services_error series.
func errorTexts(t *testing.T, families map[string]*dto.MetricFamily) map[string]string {
	t.Helper()
	texts := make(map[string]string)
	for _, metric := range families["jsonmetric_services_error"].GetMetric() {
		service, _ := labelValue(metric, "service")
		text, _ := labelValue(metric, "text")
		if metric.GetGauge().GetValue() != 1 {
			t.Errorf("Expected error series for %s to be 1, got %v", service, metric.GetGauge().GetValue())
		}
		texts[service] = text
	}
	return texts
}

func TestCollect_ErrorTextForFlatChecks(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"checks":{"db":"OK","queue":"Connection error to 10.0.0.1:6432","cache":false}}`)

	texts := errorTexts(t, families)
	if len(texts) != 1 || texts["queue"] != "Connection error to 10.0.0.1:6432" {
		t.Errorf("Expected only queue error text, got %v", texts)
	}
	category, _ := labelValue(families["jsonmetric_services_error"].GetMetric()[0], "category")
	if category != "checks" {
		t.Errorf("Expected category checks, got %q", category)
	}
}

func TestCollect_ErrorTextDisabled(t *testing.T) {
	opts := testOptions()
	opts.ErrorText = false
	families := scrapeWith(t, opts, http.StatusOK, `{"checks":{"db":"OK","queue":"Connection error to 10.0.0.1:6432","cache":false}}`)

	if _, found := families["jsonmetric_services_error"]; found {
		t.Errorf("Expected no jsonmetric_services_error when disabled")
	}
	if got := serviceValues(families)["queue"]; got != 0 {
		t.Errorf("Expected queue to be 0, got %v", got)
	}
}

func TestCleanErrorText(t *testing.T) {
	if got := cleanErrorText("a\n\tb  c", 200); got != "a b c" {
		t.Errorf("Expected whitespace collapsed, got %q", got)
	}
	if got := cleanErrorText(strings.Repeat("я", 300), 200); utf8.RuneCountInString(got) != 200 {
		t.Errorf("Expected 200 runes, got %d", utf8.RuneCountInString(got))
	}
	if got := cleanErrorText("bad\xffbyte", 200); !utf8.ValidString(got) || !strings.Contains(got, "bad") {
		t.Errorf("Expected valid UTF-8 containing bad, got %q", got)
	}
}

func TestDefaultHealthyRegex(t *testing.T) {
	healthy := regexp.MustCompile(DefaultHealthyRegex)
	for _, value := range []string{"OK", "ok", "UP", "pass", "Healthy", "success", "true"} {
		if !healthy.MatchString(value) {
			t.Errorf("Expected %q to be healthy", value)
		}
	}
	for _, value := range []string{"NOT OK", "OK, 5ms", "DOWN", "fail"} {
		if healthy.MatchString(value) {
			t.Errorf("Expected %q to be unhealthy", value)
		}
	}
}

// checkValues maps "category/service" to the value of jsonmetric_services.
func checkValues(families map[string]*dto.MetricFamily) map[string]float64 {
	values := make(map[string]float64)
	for _, metric := range families["jsonmetric_services"].GetMetric() {
		category, _ := labelValue(metric, "category")
		service, _ := labelValue(metric, "service")
		values[category+"/"+service] = metric.GetGauge().GetValue()
	}
	return values
}

func expectChecks(t *testing.T, families map[string]*dto.MetricFamily, values map[string]float64, texts map[string]string) {
	t.Helper()
	got := checkValues(families)
	for check, value := range values {
		if v, found := got[check]; !found || v != value {
			t.Errorf("Expected %s to be %v, got %v (found=%v); all: %v", check, value, v, found, got)
		}
	}
	gotTexts := errorTexts(t, families)
	if len(gotTexts) != len(texts) {
		t.Errorf("Expected error texts %v, got %v", texts, gotTexts)
	}
	for service, text := range texts {
		if gotTexts[service] != text {
			t.Errorf("Expected error text %q for %s, got %q", text, service, gotTexts[service])
		}
	}
}

func TestCollect_SpringActuator(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"status":"DOWN","components":{
		"db":{"status":"DOWN","details":{"error":"Connection refused"}},
		"diskSpace":{"status":"UP","details":{"free":1}}}}`)

	expectChecks(t, families,
		map[string]float64{"components/db": 0, "components/diskSpace": 1},
		map[string]string{"db": "Connection refused"})
}

func TestCollect_DotNetHealthChecks(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"status":"Unhealthy","entries":{
		"redis":{"status":"Unhealthy","description":"Timeout"},
		"sql":{"status":"Healthy"}}}`)

	expectChecks(t, families,
		map[string]float64{"entries/redis": 0, "entries/sql": 1},
		map[string]string{"redis": "Timeout"})
}

func TestCollect_IETFHealth(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"status":"fail","checks":{
		"db:responseTime":[{"status":"fail","output":"slow"}],
		"cpu:utilization":[{"status":"pass"},{"status":"fail","output":"85%"}]}}`)

	expectChecks(t, families,
		map[string]float64{"checks/db:responseTime": 0, "checks/cpu:utilization[0]": 1, "checks/cpu:utilization[1]": 0},
		map[string]string{"db:responseTime": "slow", "cpu:utilization[1]": "85%"})
}

func TestCollect_ObjectCheckStatusFallback(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"checks":{"a":{"state":"broken"},"b":{"status":false}}}`)

	expectChecks(t, families,
		map[string]float64{"checks/a": 0, "checks/b": 0},
		map[string]string{"a": "broken"})
}

func TestCollect_DuplicateCheckLabelsDoNotFailScrape(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"checks":{"x":[{"status":"OK"},{"status":"OK"}],"x[0]":"OK"}}`)

	if got := checkValues(families)["checks/x[0]"]; got != 1 {
		t.Errorf("Expected x[0] to be 1, got %v", got)
	}
}

func TestCollect_ObjectWithoutStatusStaysMetrics(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"checks":{"pool":{"size":5}}}`)

	if got := gaugeValue(t, families, "jsonmetric_checks_pool_size"); got != 5 {
		t.Errorf("Expected jsonmetric_checks_pool_size to be 5, got %v", got)
	}
}

func TestCollect_Non200WithJSONBody(t *testing.T) {
	families := scrape(t, http.StatusServiceUnavailable, `{"checks":{"db":"down"}}`)

	if got := gaugeValue(t, families, "probe_success"); got != 0 {
		t.Errorf("Expected probe_success to be 0, got %v", got)
	}
	if got := gaugeValue(t, families, "probe_http_status_code"); got != 503 {
		t.Errorf("Expected probe_http_status_code to be 503, got %v", got)
	}
	expectChecks(t, families, map[string]float64{"checks/db": 0}, map[string]string{"db": "down"})
}

func TestCollect_CheckObjectKeepsNumbers(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"checks":{"db":{"status":"OK","latency_ms":3,"details":{"free":7,"error":"x"}}}}`)

	if got := gaugeValue(t, families, "jsonmetric_checks_db_latency_ms"); got != 3 {
		t.Errorf("Expected jsonmetric_checks_db_latency_ms to be 3, got %v", got)
	}
	if got := gaugeValue(t, families, "jsonmetric_checks_db_details_free"); got != 7 {
		t.Errorf("Expected jsonmetric_checks_db_details_free to be 7, got %v", got)
	}
	if values := checkValues(families); len(values) != 1 || values["checks/db"] != 1 {
		t.Errorf("Expected only the db check, got %v", values)
	}
}

func TestCollect_ErrorFollowsOnlyEmittedCheck(t *testing.T) {
	for i := 0; i < 20; i++ {
		families := scrape(t, http.StatusOK, `{"checks":{"db[0]":"OK","db":[{"status":"fail","output":"slow"},{"status":"pass"}]}}`)

		healthy := checkValues(families)["checks/db[0]"] == 1
		_, hasError := errorTexts(t, families)["db[0]"]
		if healthy && hasError {
			t.Fatalf("db[0] is healthy but has an error series")
		}
	}
}

func TestCleanErrorTextStripsControlCharacters(t *testing.T) {
	if got := cleanErrorText("bad\u0000 \u001b[31mred\u001b[0m\u0007", 200); got != "bad red" {
		t.Errorf("Expected control characters and ANSI codes removed, got %q", got)
	}
}

func TestDefaultHealthyRegexAcceptsDegraded(t *testing.T) {
	healthy := regexp.MustCompile(DefaultHealthyRegex)
	for _, value := range []string{"warn", "Degraded"} {
		if !healthy.MatchString(value) {
			t.Errorf("Expected %q to be healthy", value)
		}
	}
}

func TestCollect_SpringCompositeComponents(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"status":"DOWN","components":{"db":{"status":"DOWN","components":{
		"primary":{"status":"DOWN","details":{"error":"Connection refused"}},
		"replica":{"status":"UP","details":{"lag":2}}}}}}`)

	expectChecks(t, families,
		map[string]float64{"components/db": 0, "components_db_components/primary": 0, "components_db_components/replica": 1},
		map[string]string{"db": "DOWN", "primary": "Connection refused"})
	if got := gaugeValue(t, families, "jsonmetric_components_db_components_replica_details_lag"); got != 2 {
		t.Errorf("Expected replica lag to be 2, got %v", got)
	}
}

func TestCollect_TopLevelCheckObject(t *testing.T) {
	families := scrape(t, http.StatusOK, `{"db":{"status":"DOWN","error":"x"}}`)

	expectChecks(t, families, map[string]float64{"/db": 0}, map[string]string{"db": "x"})
}

func TestCollect_MessageKeyThroughArray(t *testing.T) {
	opts := testOptions()
	opts.MessageKeys = []string{"errors.0.message"}
	families := scrapeWith(t, opts, http.StatusOK, `{"checks":{"db":{"status":"DOWN","errors":[{"message":"first"},{"message":"second"}]}}}`)

	expectChecks(t, families, map[string]float64{"checks/db": 0}, map[string]string{"db": "first"})
}

func TestCollect_Non503JSONBodyIsNotParsed(t *testing.T) {
	families := scrape(t, http.StatusUnauthorized, `{"error":{"message":"Unauthorized"}}`)

	for name := range families {
		if strings.HasPrefix(name, "jsonmetric_") {
			t.Errorf("Expected no JSON metrics for 401, got %s", name)
		}
	}
}
