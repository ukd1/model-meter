package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

type RouteTarget struct{ Backend, Model string }
type RoutingStrategy interface {
	Pick(group string, members []RouteTarget, load func(string) int64) (RouteTarget, error)
}

// Register factories at initialization so each router owns its strategy state.
var strategyRegistry = map[string]func() RoutingStrategy{
	"least_busy": func() RoutingStrategy { return &leastBusy{next: make(map[string]int)} },
}

func newRoutingStrategy(name string) (RoutingStrategy, error) {
	factory := strategyRegistry[name]
	if factory == nil {
		return nil, fmt.Errorf("unknown routing strategy %q", name)
	}
	return factory(), nil
}

type leastBusy struct {
	mu   sync.Mutex
	next map[string]int
}

func (s *leastBusy) Pick(key string, members []RouteTarget, load func(string) int64) (RouteTarget, error) {
	if len(members) == 0 {
		return RouteTarget{}, errors.New("no routing candidates")
	}
	if len(members) == 1 {
		return members[0], nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	start := s.next[key] % len(members)
	best := start
	minimum := load(members[start].Backend)
	for offset := 1; offset < len(members); offset++ {
		i := (start + offset) % len(members)
		if n := load(members[i].Backend); n < minimum {
			best, minimum = i, n
		}
	}
	// Wildcard backends accept arbitrary client model names. Bound cursor storage.
	if len(key) > 256 {
		key = "\x00" + hash(key)
	}

	if _, exists := s.next[key]; !exists && len(s.next) >= 8192 {
		clear(s.next)
	}
	s.next[key] = (best + 1) % len(members)
	return members[best], nil
}

type Backend struct {
	Name   string
	URL    string
	APIKey string `json:"api_key"`
	Models []string
}
type modelGroup struct {
	Strategy string
	Members  []RouteTarget
	picker   RoutingStrategy
}
type Router struct {
	configured bool
	backends   []Backend
	byName     map[string]Backend
	groups     map[string]modelGroup
	direct     RoutingStrategy
	loads      map[string]*atomic.Int64
	pickMu     sync.Mutex
}

func loadRouterConfig(backendsJSON, groupsJSON, legacyURL, legacyKey string) (*Router, error) {
	r := &Router{configured: backendsJSON != "" || groupsJSON != "", byName: map[string]Backend{}, loads: map[string]*atomic.Int64{}}
	r.direct, _ = newRoutingStrategy("least_busy")
	if backendsJSON == "" {
		r.backends = []Backend{{Name: "default", URL: legacyURL, APIKey: legacyKey}}
	} else if json.Unmarshal([]byte(backendsJSON), &r.backends) != nil || len(r.backends) == 0 {
		return nil, errors.New("BACKENDS must be a non-empty JSON array")
	}
	for i := range r.backends {
		b := &r.backends[i]
		if strings.TrimSpace(b.Name) == "" {
			return nil, fmt.Errorf("BACKENDS entry %d requires a name", i)
		}
		if _, ok := r.byName[b.Name]; ok {
			return nil, fmt.Errorf("duplicate backend %q", b.Name)
		}
		b.URL = strings.TrimRight(b.URL, "/")
		u, err := url.Parse(b.URL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("invalid upstream URL for backend %q", b.Name)
		}
		if backendsJSON != "" && (u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "") {
			return nil, fmt.Errorf("backend %q requires a base URL without credentials, query or fragment", b.Name)
		}
		r.byName[b.Name] = *b
		r.loads[b.Name] = new(atomic.Int64)
	}
	if groupsJSON != "" && (json.Unmarshal([]byte(groupsJSON), &r.groups) != nil || r.groups == nil) {
		return nil, errors.New("MODEL_GROUPS must be a JSON object")
	}
	for name, g := range r.groups {
		if strings.TrimSpace(name) == "" || len(g.Members) == 0 {
			return nil, errors.New("MODEL_GROUPS requires named groups with non-empty members")
		}
		for _, target := range g.Members {
			if _, ok := r.byName[target.Backend]; !ok || strings.TrimSpace(target.Model) == "" {
				return nil, fmt.Errorf("invalid backend or model in group %q", name)
			}
		}
		if g.Strategy == "" {
			g.Strategy = "least_busy"
		}
		var err error
		if g.picker, err = newRoutingStrategy(g.Strategy); err != nil {
			return nil, err
		}
		r.groups[name] = g
	}
	return r, nil
}
func (r *Router) load(backend string) int64 { return r.loads[backend].Load() }
func (r *Router) Acquire(target RouteTarget) func() {
	count := r.loads[target.Backend]
	count.Add(1)
	return sync.OnceFunc(func() { count.Add(-1) })
}

// Select and reserve together so simultaneous picks observe earlier reservations.
func (r *Router) reserve(model string, group modelGroup) (RouteTarget, func(), error) {
	picker := group.picker
	members := group.Members
	if picker == nil {
		picker = r.direct
		var wildcard []RouteTarget
		for _, b := range r.backends {
			target := RouteTarget{b.Name, model}
			if len(b.Models) == 0 {
				wildcard = append(wildcard, target)
			} else if slices.Contains(b.Models, model) {
				members = append(members, target)
			}
		}
		if len(members) == 0 {
			members = wildcard
		}
	}
	r.pickMu.Lock()
	defer r.pickMu.Unlock()
	target, err := picker.Pick(model, members, r.load)
	if err != nil {
		return RouteTarget{}, nil, err
	}
	return target, r.Acquire(target), nil
}
