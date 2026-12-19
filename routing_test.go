package main

import "testing"

func TestRouterConfig(t *testing.T) {
	const backends = `[{"name":"a","url":"http://host/","models":["x"]},{"name":"b","url":"https://host","api_key":"test"}]`
	const groups = `{"fast":{"members":[{"backend":"a","model":"x"}]}}`
	r, err := loadRouterConfig(backends, groups, "invalid", "unused")
	if err != nil || !r.configured || r.byName["a"].URL != "http://host" || r.byName["b"].APIKey != "test" || r.groups["fast"].Strategy != "least_busy" {
		t.Fatal("invalid resolved config", err)
	}
	r, err = loadRouterConfig("", "", "https://legacy/", "key")
	if err != nil || r.configured || r.backends[0].Name != "default" || r.backends[0].APIKey != "key" {
		t.Fatal("invalid legacy config", err)
	}
	for _, tc := range [][2]string{
		{`[{"name":"a","url":"http://one"},{"name":"a","url":"http://two"}]`, ""},
		{`[{"name":"a","url":"ftp://one"}]`, ""},
		{backends, `{"x":{"strategy":"other","members":[{"backend":"a","model":"x"}]}}`},
		{backends, `{"x":{"members":[{"backend":"missing","model":"x"}]}}`},
		{backends, `{"x":{"members":[]}}`},
	} {
		if _, err := loadRouterConfig(tc[0], tc[1], "", ""); err == nil {
			t.Fatal("accepted invalid configuration", tc)
		}
	}
}
func TestLeastBusyRotation(t *testing.T) {
	s, _ := newRoutingStrategy("least_busy")
	members := []RouteTarget{{"a", "x"}, {"b", "y"}, {"c", "z"}}
	load := func(b string) int64 {
		if b == "b" {
			return 1
		}
		return 0
	}
	for _, want := range []string{"a", "c", "a", "c"} {
		got, err := s.Pick("one", members, load)
		if err != nil || got.Backend != want {
			t.Fatalf("pick = %v, %v; want %s", got, err, want)
		}
	}
	if _, err := s.Pick("empty", nil, load); err == nil {
		t.Fatal("accepted empty members")
	}
	if _, err := newRoutingStrategy("other"); err == nil {
		t.Fatal("accepted unknown strategy")
	}
	r, _ := loadRouterConfig("", "", "http://legacy", "")
	release := r.Acquire(RouteTarget{Backend: "default"})
	release()
	release()
	if r.load("default") != 0 {
		t.Fatal("release is not idempotent")
	}
}

func TestDirectCandidates(t *testing.T) {
	r, err := loadRouterConfig(`[{"name":"wild","url":"http://wild"},{"name":"one","url":"http://one","models":["x"]},{"name":"two","url":"http://two","models":["x"]}]`, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []RouteTarget{{"one", "x"}, {"two", "x"}, {"wild", "other"}} {
		target, release, err := r.reserve(tc.Model, modelGroup{})
		if err != nil {
			t.Fatal(err)
		}
		release()
		if target != tc {
			t.Fatalf("got %v, want %v", target, tc)
		}
	}
}
