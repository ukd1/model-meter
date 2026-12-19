package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func configureBackends(t *testing.T, a *App, backends []Backend, groups string) {
	t.Helper()
	raw, err := json.Marshal(backends)
	if err != nil {
		t.Fatal(err)
	}
	a.router, err = loadRouterConfig(string(raw), groups, "invalid", "ignored")
	if err != nil {
		t.Fatal(err)
	}
}
func responseText(t *testing.T, res *http.Response, status int) string {
	t.Helper()
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if res.StatusCode != status || err != nil {
		t.Fatalf("response status %d (want %d), read error %v", res.StatusCode, status, err)
	}
	return string(body)
}

func TestBackendInference(t *testing.T) {
	const raw = " { \"model\" : \"beta\" } "
	a, s, key := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key-a" || r.Header.Get("X-Api-Key") != "" {
			t.Error("incorrect credentials for A")
		}
		io.WriteString(w, `{"model":"alpha"}`)
	})
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "key-b" || r.Header.Get("Authorization") != "" {
			t.Error("incorrect credentials for B")
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != raw {
			t.Error("direct model body changed")
		}
		io.WriteString(w, `{"model":"beta"}`)
	}))
	defer b.Close()
	configureBackends(t, a, []Backend{{Name: "a", URL: a.upstream, APIKey: "key-a", Models: []string{"alpha"}}, {Name: "b", URL: b.URL, APIKey: "key-b", Models: []string{"beta"}}}, "")
	a.modelAliases = map[string]string{"alias": "alpha"}
	if got := responseText(t, call(t, s, "/v1/messages", key, raw), 200); !strings.Contains(got, "beta") {
		t.Fatal(got)
	}
	for _, model := range []string{"alpha", "alias"} {
		if got := responseText(t, call(t, s, "/v1/responses", key, `{"model":"`+model+`"}`), 200); !strings.Contains(got, "alpha") {
			t.Fatal(got)
		}
	}
	if got := responseText(t, call(t, s, "/v1/responses", key, `{"model":"missing"}`), 400); !strings.Contains(got, "model not available") {
		t.Fatal(got)
	}
	awaitRows(t, a, 4)
	var outcome string
	if err := a.db.QueryRow("SELECT outcome FROM requests WHERE model='missing'").Scan(&outcome); err != nil || outcome != "rejected" {
		t.Fatal(outcome, err)
	}
}
func TestGroupStreamAndAuthorization(t *testing.T) {
	a, s, key := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model         string
			StreamOptions struct {
				Usage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "member" || !req.StreamOptions.Usage {
			t.Error("incorrect stream request", req, err)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
			t.Error("unexpected upstream credential")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"model\":\"member\",\"usage\":{\"prompt_tokens\":7}}\n\n")
		w.(http.Flusher).Flush()
		io.WriteString(w, "data: [DONE]\n\n")
	})
	configureBackends(t, a, []Backend{{Name: "a", URL: a.upstream, Models: []string{"member"}}}, `{"fast":{"members":[{"backend":"a","model":"member"}]}}`)
	a.modelAliases = map[string]string{"fast": "missing"}
	restrict := func(models string) {
		if _, err := a.db.Exec("UPDATE keys SET allowed_models=?", models); err != nil {
			t.Fatal(err)
		}
	}
	const body = `{"model":"fast","stream":true}`
	restrict(`["fast"]`)
	got := responseText(t, call(t, s, "/v1/chat/completions", key, body), 200)
	if !strings.Contains(got, "[DONE]") {
		t.Fatal("incomplete stream")
	}
	awaitRows(t, a, 1)
	var model string
	var tokens int
	if err := a.db.QueryRow("SELECT model,input_tokens FROM requests").Scan(&model, &tokens); err != nil || model != "fast" || tokens != 7 {
		t.Fatal(model, tokens, err)
	}
	restrict(`["member"]`)
	responseText(t, call(t, s, "/v1/chat/completions", key, body), 403)
}
func TestBackendConcurrentReservations(t *testing.T) {
	entered := make(chan struct{})
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	var hits [2]atomic.Int32
	handler := func(i int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if hits[i].Add(1) == 1 && i == 0 {
				close(entered)
				<-unblock
			}
			time.Sleep(time.Duration(rand.IntN(5)) * time.Millisecond)
			fmt.Fprint(w, i)
		}
	}
	a, s, key := fixture(t, handler(0))
	b := httptest.NewServer(handler(1))
	defer b.Close()
	defer release()
	configureBackends(t, a, []Backend{{Name: "a", URL: a.upstream}, {Name: "b", URL: b.URL}}, `{"fast":{"members":[{"backend":"a","model":"x"},{"backend":"b","model":"y"}]}}`)
	const path = "/v1/responses"
	const body = `{"model":"fast"}`
	var wg sync.WaitGroup
	send := func() {
		defer wg.Done()
		responseText(t, call(t, s, path, key, body), 200)
	}
	wg.Add(1)
	go send()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first dispatch timed out")
	}
	if a.router.load("a") != 1 {
		t.Fatal("blocked backend not counted")
	}
	if got := responseText(t, call(t, s, path, key, body), 200); got != "1" {
		t.Fatalf("second request reached %s", got)
	}
	release()
	wg.Wait()
	wg.Add(20)
	for range 20 {
		go send()
	}
	wg.Wait()
	for i, name := range []string{"a", "b"} {
		if hits[i].Load() <= 1 || a.router.load(name) != 0 {
			t.Fatal("invalid final state", name, hits[i].Load(), a.router.load(name))
		}
	}
}

func TestBackendCatalog(t *testing.T) {
	var calls atomic.Int32
	a, s, key := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer catalog" {
			t.Error("incorrect discovery request")
		}
		switch r.URL.EscapedPath() {
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"fast"},{"id":"x"},{"id":"org/z","size":9007199254740993}]}`)
		case "/v1/models/org%2Fz":
			w.Header().Set("Content-Type", "application/vnd.model+json")
			io.WriteString(w, `{"id":"org/z","extra":true}`)
		default:
			w.WriteHeader(404)
		}
	})
	configureBackends(t, a, []Backend{{Name: "explicit", URL: a.upstream, Models: []string{"fast", "x"}}, {Name: "wild", URL: a.upstream, APIKey: "catalog"}}, `{"fast":{"members":[{"backend":"explicit","model":"x"}]}}`)
	list := func() []map[string]any {
		res := call(t, s, "/v1/models?ignore=1", key, "")
		raw := responseText(t, res, 200)
		var catalog struct {
			Object string
			Data   []map[string]any
		}
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&catalog); err != nil || catalog.Object != "list" {
			t.Fatal(raw, err)
		}
		return catalog.Data
	}
	want := []map[string]any{{"id": "fast", "object": "model", "owned_by": "model-meter"}, {"id": "x", "object": "model", "owned_by": "explicit"}, {"id": "org/z", "size": json.Number("9007199254740993")}}
	if got := list(); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	for i, id := range []string{"fast", "x"} {
		raw := responseText(t, call(t, s, "/v1/models/"+id, key, ""), 200)
		var item map[string]any
		if json.Unmarshal([]byte(raw), &item) != nil || !reflect.DeepEqual(item, want[i]) {
			t.Fatal(raw)
		}
	}
	res := call(t, s, "/v1/models/org%2Fz?ignore=2", key, "")
	if got := responseText(t, res, 200); got != `{"id":"org/z","extra":true}` || res.Header.Get("Content-Type") != "application/vnd.model+json" {
		t.Fatal(got)
	}
	responseText(t, call(t, s, "/v1/models/missing", key, ""), 404)
	if _, err := a.db.Exec(`UPDATE keys SET allowed_models='["fast"]'`); err != nil {
		t.Fatal(err)
	}
	if got := list(); !reflect.DeepEqual(got, want[:1]) {
		t.Fatal(got)
	}
	responseText(t, call(t, s, "/v1/models/org%2Fz", key, ""), 403)
	responseText(t, call(t, s, "/v1/models", "invalid", ""), 401)
	if n := calls.Load(); n != 4 {
		t.Fatal("unexpected wildcard calls", n)
	}
}

func TestLegacyRouterForwarding(t *testing.T) {
	a, s, key := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer legacy" {
			t.Error("incorrect legacy authentication")
		}
		w.WriteHeader(202)
		io.WriteString(w, r.URL.RequestURI())
	})
	var err error
	a.router, err = loadRouterConfig("", "", a.upstream, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/models?limit=3", "/v1/models/one?format=json", "/v1/responses"} {
		body := ""
		if path == "/v1/responses" {
			body = `{"model":"any"}`
		}
		if got := responseText(t, call(t, s, path, key, body), 202); got != path {
			t.Fatalf("expected %s, got %s", path, got)
		}
	}
}
func TestBackendReleaseAfterFailure(t *testing.T) {
	a, s, key := fixture(t, emptyUpstream)
	down := httptest.NewServer(http.HandlerFunc(emptyUpstream))
	down.Close()
	configureBackends(t, a, []Backend{{Name: "down", URL: down.URL}}, "")
	responseText(t, call(t, s, "/v1/messages", key, `{"model":"any"}`), 502)
	if a.router.load("down") != 0 {
		t.Fatal("dial failure leaked reservation")
	}
}
