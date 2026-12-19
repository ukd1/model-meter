package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// Discovery responses are buffered so a malformed or interrupted upstream can
// be skipped before committing any part of its response to the caller.
func (a *App) fetchModel(r *http.Request, b Backend, path string) ([]byte, string, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", b.URL+path, nil)
	if err != nil {
		return nil, "", false
	}
	setUpstreamHeaders(req, r, b.APIKey)
	res, err := a.client.Do(req)
	if err != nil {
		return nil, "", false
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, "", false
	}
	const limit = 8 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	return body, res.Header.Get("Content-Type"), err == nil && len(body) <= limit
}
func modelEntry(id, owner string) map[string]string {
	return map[string]string{"id": id, "object": "model", "owned_by": owner}
}
func (a *App) serveModels(w http.ResponseWriter, r *http.Request, allowed string) (int, string) {
	router := a.router
	if id, lookup := strings.CutPrefix(r.URL.Path, "/v1/models/"); lookup {
		if !allowedValue(allowed, id) {
			fail(w, 403, "model not permitted for this key")
			return 403, "rejected"
		}
		if _, ok := router.groups[id]; ok {
			reply(w, 200, modelEntry(id, "model-meter"))
			return 200, "complete"
		}
		for _, b := range router.backends {
			if slices.Contains(b.Models, id) {
				reply(w, 200, modelEntry(id, b.Name))
				return 200, "complete"
			}
		}
		for _, b := range router.backends {
			if len(b.Models) != 0 {
				continue
			}
			if body, ct, ok := a.fetchModel(r, b, "/v1/models/"+url.PathEscape(id)); ok {
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				w.WriteHeader(200)
				if _, err := w.Write(body); err != nil {
					return 200, "client_disconnected"
				}
				return 200, "complete"
			}
		}
		fail(w, 404, "model not found")
		return 404, "complete"
	}
	entries := []any{}
	seen := map[string]bool{}
	add := func(id string, entry any) {
		if id != "" && !seen[id] && allowedValue(allowed, id) {
			seen[id] = true
			entries = append(entries, entry)
		}
	}
	names := make([]string, 0, len(router.groups))
	for name := range router.groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		add(name, modelEntry(name, "model-meter"))
	}
	for _, b := range router.backends {
		if len(b.Models) > 0 {
			for _, id := range b.Models {
				add(id, modelEntry(id, b.Name))
			}
			continue
		}
		body, _, ok := a.fetchModel(r, b, "/v1/models")
		var list struct{ Data []json.RawMessage }
		if !ok || json.Unmarshal(body, &list) != nil {
			continue
		}
		for _, entry := range list.Data {
			var item struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(entry, &item) == nil {
				add(item.ID, entry)
			}
		}
	}
	reply(w, 200, map[string]any{"object": "list", "data": entries})
	return 200, "complete"
}
