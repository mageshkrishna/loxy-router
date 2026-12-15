package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// modelListTimeout bounds each backend's answer, so one hung server can't hold
// up the list for the others.
const modelListTimeout = 5 * time.Second

// maxModelListBytes caps one backend's list.
const maxModelListBytes = 4 << 20

// ServeModelList answers GET /v1/models (OpenAI) and GET /api/tags (Ollama)
// with the models of every UP backend, each once. These requests name no model,
// so they can't be routed like the others, and one backend's answer would hide
// what the rest serve.
func (p *Proxy) ServeModelList(w http.ResponseWriter, r *http.Request) {
	listKey, idKey := "data", "id"
	ollama := r.URL.Path == "/api/tags"
	if ollama {
		listKey, idKey = "models", "name"
	}

	var backends []*Backend
	for _, b := range p.sched.pool.All() {
		// vLLM has no /api/tags, and prefill backends serve nobody directly.
		if b.Status() != StatusUp || b.Role == RolePrefill || (ollama && b.Type == "vllm") {
			continue
		}
		backends = append(backends, b)
	}

	lists := make([][]json.RawMessage, len(backends))
	answered := make([]bool, len(backends))
	var wg sync.WaitGroup
	for i, b := range backends {
		wg.Go(func() {
			items, err := p.fetchModels(r, b, listKey)
			if err != nil {
				slog.Warn("model list failed", "backend", b.Name, "err", err.Error())
				return
			}
			lists[i], answered[i] = items, true
		})
	}
	wg.Wait()

	merged := []json.RawMessage{} // never null in JSON
	seen := map[string]bool{}
	ok := false
	for i, b := range backends {
		ok = ok || answered[i]
		for _, item := range lists[i] {
			var fields map[string]json.RawMessage
			var id string
			if json.Unmarshal(item, &fields) != nil || json.Unmarshal(fields[idKey], &id) != nil {
				continue
			}
			// Offer only what the router would send to this backend.
			name := normalizeModel(id)
			if seen[name] || !b.supportsModel(name) {
				continue
			}
			seen[name] = true
			merged = append(merged, item)
		}
	}
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "no available backend")
		return
	}
	out := map[string]any{listKey: merged}
	if !ollama {
		out["object"] = "list"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// fetchModels returns b's model entries as the engine wrote them.
func (p *Proxy) fetchModels(r *http.Request, b *Backend, listKey string) ([]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(r.Context(), modelListTimeout)
	defer cancel()
	r = r.Clone(ctx)
	// Asking for compression ourselves would mean undoing it ourselves.
	r.Header.Del("Accept-Encoding")
	resp, err := p.forward(r, b, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxModelListBytes)).Decode(&body); err != nil {
		return nil, err
	}
	var items []json.RawMessage
	err = json.Unmarshal(body[listKey], &items)
	return items, err
}
