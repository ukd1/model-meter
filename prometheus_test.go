package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func getMetrics(t *testing.T, s *httptest.Server, method string, cookie *http.Cookie, authHeader string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(body)
}

func assertContainsLine(t *testing.T, body, want string) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if line == want {
			return
		}
	}
	t.Fatalf("missing line %q in metrics output:\n%s", want, body)
}

func TestPrometheusAuthAndContentType(t *testing.T) {
	a, s, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{}`)
	})
	seedTestUser(t, a, "Alice", "alice-password-123")

	adminCookie := testDashboardCookie(t, s, "admin-secret")
	if adminCookie == nil {
		t.Fatal("failed to obtain admin session cookie")
	}
	userCookie := testDashboardCookie(t, s, "alice:alice-password-123")
	if userCookie == nil {
		t.Fatal("failed to obtain regular user session cookie")
	}

	const secret = "metrics-scrape-secret-token"
	t.Setenv("METRICS_TOKEN", "")

	// No credentials -> 401.
	res, body := getMetrics(t, s, http.MethodGet, nil, "")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credentials: got %d, want 401", res.StatusCode)
	}
	var errResp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &errResp); err != nil || errResp.Error.Message != "metrics access required" {
		t.Fatalf("unexpected 401 body: %q", body)
	}

	// Bearer token when METRICS_TOKEN is unset -> 401.
	res, _ = getMetrics(t, s, http.MethodGet, nil, "Bearer "+secret)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bearer with unset METRICS_TOKEN: got %d, want 401", res.StatusCode)
	}

	// Enable METRICS_TOKEN.
	t.Setenv("METRICS_TOKEN", secret)

	// Wrong bearer token -> 401, must not echo token.
	for _, hdr := range []string{"Bearer wrong-token", "Bearer ", "Basic " + secret, "Token " + secret} {
		res, body = getMetrics(t, s, http.MethodGet, nil, hdr)
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("header %q: got %d, want 401", hdr, res.StatusCode)
		}
		if strings.Contains(body, secret) || strings.Contains(body, "wrong-token") {
			t.Fatalf("401 response echoed credential: %q", body)
		}
	}

	// Wrong bearer token must not fall back to admin cookie.
	res, _ = getMetrics(t, s, http.MethodGet, adminCookie, "Bearer wrong-token")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer with admin cookie: got %d, want 401", res.StatusCode)
	}

	// Non-admin user session cookie -> 401.
	res, _ = getMetrics(t, s, http.MethodGet, userCookie, "")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("non-admin session cookie: got %d, want 401", res.StatusCode)
	}

	// Correct bearer token -> 200 + Prometheus exposition Content-Type.
	res, body = getMetrics(t, s, http.MethodGet, nil, "Bearer "+secret)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("valid bearer: got %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want %q", got, "text/plain; version=0.0.4; charset=utf-8")
	}
	assertContainsLine(t, body, "model_meter_up 1")

	// HEAD with valid bearer -> 200 with exposition Content-Type and empty body.
	res, body = getMetrics(t, s, http.MethodHead, nil, "Bearer "+secret)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /metrics: got %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("HEAD Content-Type = %q", got)
	}
	if body != "" {
		t.Fatalf("HEAD body not empty: %q", body)
	}

	// Admin dashboard session cookie with no Authorization header -> 200.
	res = sessionRequest(t, s, http.MethodGet, "/metrics", "", adminCookie, false, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("admin cookie: got %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("admin cookie Content-Type = %q", got)
	}
	adminBody, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsLine(t, string(adminBody), "model_meter_up 1")
}

func TestPrometheusMethodNotAllowedAndExactRoute(t *testing.T) {
	_, s, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{}`)
	})
	t.Setenv("METRICS_TOKEN", "method-test-token")

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		res, body := getMetrics(t, s, method, nil, "Bearer method-test-token")
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /metrics: got %d, want 405", method, res.StatusCode)
		}
		if !strings.Contains(body, `"proxy_error"`) {
			t.Fatalf("%s /metrics: expected JSON fail response, got %q", method, body)
		}
	}

	// Exact match: /metrics/extra must not hit metricsHandler.
	req, _ := http.NewRequest(http.MethodGet, s.URL+"/metrics/extra", nil)
	req.Header.Set("Authorization", "Bearer method-test-token")
	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /metrics/extra: got %d, want 404", res.StatusCode)
	}
}

func TestPrometheusMetricValuesAndNullHandling(t *testing.T) {
	a, s, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{}`)
	})
	t.Setenv("METRICS_TOKEN", "values-secret")

	now := time.Now().UTC().Format(time.RFC3339Nano)
	seed := []struct {
		model      string
		method     string
		path       string
		status     int
		durationMs int64
		inTok      any
		outTok     any
		cachedTok  any
		outcome    string
	}{
		// alpha: two identical completed chat rows + one error with NULL tokens.
		{"alpha", "POST", "/v1/chat/completions", 200, 1250, 100, 40, 10, "complete"},
		{"alpha", "POST", "/v1/chat/completions", 200, 250, 50, 20, nil, "complete"},
		{"alpha", "POST", "/v1/chat/completions", 502, 500, nil, nil, nil, "upstream_error"},
		// beta: all NULL tokens (unmetered) -> must be absent from tokens_total.
		{"beta", "POST", "/v1/messages", 200, 300, nil, nil, nil, "complete"},
		// zero-tok: explicit 0 tokens -> sum is 0, must be absent from tokens_total.
		{"zero-tok", "POST", "/v1/responses", 200, 100, 0, 0, 0, "complete"},
	}
	for _, r := range seed {
		_, err := a.db.Exec(
			`INSERT INTO requests(key_id,time,model,method,path,source,status,duration_ms,input_tokens,output_tokens,cached_tokens,outcome) VALUES(NULL,?,?,?,?, '127.0.0.1', ?,?,?,?,?,?)`,
			now, r.model, r.method, r.path, r.status, r.durationMs, r.inTok, r.outTok, r.cachedTok, r.outcome,
		)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Simulate dropped and queued records.
	a.dropped.Add(3)
	a.stopLogger()
	a.records = make(chan requestRecord, 4)
	a.records <- requestRecord{}
	a.records <- requestRecord{}
	defer func() {
		// Restore a running logger so fixture cleanup's stopLogger() succeeds.
		a.startLogger()
	}()

	res, body := getMetrics(t, s, http.MethodGet, nil, "Bearer values-secret")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics: got %d, want 200", res.StatusCode)
	}

	// Verify deterministic output across two scrapes.
	_, body2 := getMetrics(t, s, http.MethodGet, nil, "Bearer values-secret")
	if body != body2 {
		t.Fatalf("metrics output not deterministic:\n--- first ---\n%s\n--- second ---\n%s", body, body2)
	}

	// Verify all required TYPE headers.
	for _, line := range []string{
		"# TYPE model_meter_up gauge",
		"model_meter_up 1",
		"# TYPE model_meter_requests_total counter",
		`model_meter_requests_total{model="alpha",path="/v1/chat/completions",outcome="complete",status="200"} 2`,
		`model_meter_requests_total{model="alpha",path="/v1/chat/completions",outcome="upstream_error",status="502"} 1`,
		`model_meter_requests_total{model="beta",path="/v1/messages",outcome="complete",status="200"} 1`,
		`model_meter_requests_total{model="zero-tok",path="/v1/responses",outcome="complete",status="200"} 1`,
		"# TYPE model_meter_tokens_total counter",
		`model_meter_tokens_total{model="alpha",type="cached"} 10`,
		`model_meter_tokens_total{model="alpha",type="input"} 150`,
		`model_meter_tokens_total{model="alpha",type="output"} 60`,
		"# TYPE model_meter_request_duration_seconds summary",
		`model_meter_request_duration_seconds_sum{model="alpha"} 2`,
		`model_meter_request_duration_seconds_count{model="alpha"} 3`,
		`model_meter_request_duration_seconds_sum{model="beta"} 0.3`,
		`model_meter_request_duration_seconds_count{model="beta"} 1`,
		`model_meter_request_duration_seconds_sum{model="zero-tok"} 0.1`,
		`model_meter_request_duration_seconds_count{model="zero-tok"} 1`,
		"# TYPE model_meter_inflight_requests gauge",
		"model_meter_inflight_requests 0",
		"# TYPE model_meter_dropped_records_total counter",
		"model_meter_dropped_records_total 3",
		"# TYPE model_meter_queued_records gauge",
		"model_meter_queued_records 2",
	} {
		assertContainsLine(t, body, line)
	}

	// NULL-only and zero-sum models must not appear in model_meter_tokens_total.
	if strings.Contains(body, `model_meter_tokens_total{model="beta"`) {
		t.Fatalf("all-NULL model emitted in model_meter_tokens_total:\n%s", body)
	}
	if strings.Contains(body, `model_meter_tokens_total{model="zero-tok"`) {
		t.Fatalf("zero-sum model emitted in model_meter_tokens_total:\n%s", body)
	}
}

func TestPrometheusLabelEscaping(t *testing.T) {
	a, s, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{}`)
	})
	t.Setenv("METRICS_TOKEN", "escape-secret")

	weirdModel := "model \"quoted\"\\slash\nnewline"
	escapedModel := `model \"quoted\"\\slash\nnewline`

	_, err := a.db.Exec(
		`INSERT INTO requests(key_id,time,model,method,path,source,status,duration_ms,input_tokens,output_tokens,cached_tokens,outcome) VALUES(NULL,?,?,?,'/v1/chat/completions','127.0.0.1',200,1500,11,7,NULL,'complete')`,
		time.Now().UTC().Format(time.RFC3339Nano), weirdModel, "POST",
	)
	if err != nil {
		t.Fatal(err)
	}

	res, body := getMetrics(t, s, http.MethodGet, nil, "Bearer escape-secret")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics: got %d, want 200", res.StatusCode)
	}

	assertContainsLine(t, body, `model_meter_requests_total{model="`+escapedModel+`",path="/v1/chat/completions",outcome="complete",status="200"} 1`)
	assertContainsLine(t, body, `model_meter_tokens_total{model="`+escapedModel+`",type="input"} 11`)
	assertContainsLine(t, body, `model_meter_tokens_total{model="`+escapedModel+`",type="output"} 7`)
	assertContainsLine(t, body, `model_meter_request_duration_seconds_sum{model="`+escapedModel+`"} 1.5`)
	assertContainsLine(t, body, `model_meter_request_duration_seconds_count{model="`+escapedModel+`"} 1`)
}

func TestPrometheusInflightGauge(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	_, s, key := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"slow-model","usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	})
	t.Setenv("METRICS_TOKEN", "inflight-secret")

	// Before any proxy request, inflight must be 0.
	res, body := getMetrics(t, s, http.MethodGet, nil, "Bearer inflight-secret")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("initial /metrics: got %d", res.StatusCode)
	}
	assertContainsLine(t, body, "model_meter_inflight_requests 0")

	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, s.URL+"/v1/chat/completions", strings.NewReader(`{"model":"slow-model"}`))
		if err != nil {
			done <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.Client().Do(req)
		if err != nil {
			done <- err
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		done <- nil
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("upstream was not reached")
	}

	res, body = getMetrics(t, s, http.MethodGet, nil, "Bearer inflight-secret")
	if res.StatusCode != http.StatusOK {
		close(release)
		t.Fatalf("in-flight /metrics: got %d", res.StatusCode)
	}
	assertContainsLine(t, body, "model_meter_inflight_requests 1")

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}

	// Wait briefly for the server handler defer to finish after client receives response body.
	deadline := time.Now().Add(2 * time.Second)
	for {
		res, body = getMetrics(t, s, http.MethodGet, nil, "Bearer inflight-secret")
		if res.StatusCode == http.StatusOK && strings.Contains(body, "\nmodel_meter_inflight_requests 0\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("inflight gauge did not return to 0:\n%s", body)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPrometheusBareAppAndDatabaseUnavailable(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "bare.db"))
	if err != nil {
		t.Fatal(err)
	}
	// Bare App with nil records channel and zero-value counters.
	a := &App{db: db}
	h := a.handler()
	t.Setenv("METRICS_TOKEN", "bare-secret")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer bare-secret")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bare App /metrics: got %d, want 200", rec.Code)
	}
	assertContainsLine(t, rec.Body.String(), "model_meter_queued_records 0")
	assertContainsLine(t, rec.Body.String(), "model_meter_dropped_records_total 0")
	assertContainsLine(t, rec.Body.String(), "model_meter_inflight_requests 0")

	// Close DB and confirm 500 with generic body and no SQL error leakage.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	prevLog := log.Writer()
	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(prevLog)

	// Unauthenticated request against closed DB must still fail auth with 401 first.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated on closed DB: got %d, want 401", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer bare-secret")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("closed DB /metrics: got %d, want 500", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("closed DB Content-Type = %q, want text/plain", ct)
	}
	if rec.Body.String() != "metrics unavailable\n" {
		t.Fatalf("closed DB body = %q, want %q", rec.Body.String(), "metrics unavailable\n")
	}
	if strings.Contains(logBuf.String(), "bare-secret") {
		t.Fatalf("token leaked into log: %q", logBuf.String())
	}
}
