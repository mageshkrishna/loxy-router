package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"sync"
	"time"
)

// Tokenizer turns a request into the token IDs the engine will see, by asking
// a backend's /tokenize endpoint (vLLM and the llm-d simulator both serve it).
// Asking the engine, instead of tokenizing in Go, guarantees the same
// tokenizer and chat template, so the IDs line up with its KV cache events.
// Results are cached: agents resend the same conversation prefix constantly.
type Tokenizer struct {
	client  *http.Client
	timeout time.Duration

	mu    sync.Mutex
	cache map[uint64][]uint32
	order []uint64 // FIFO eviction
	limit int
}

func NewTokenizer(timeout time.Duration) *Tokenizer {
	return &Tokenizer{
		client:  &http.Client{},
		timeout: timeout,
		cache:   map[uint64][]uint32{},
		limit:   4096,
	}
}

var errNoPrompt = errors.New("request has no messages or prompt")

// tokenizeBody builds the /tokenize request for an OpenAI chat or completion
// body. A prompt that is already token IDs is returned directly.
func tokenizeBody(body []byte) (req []byte, direct []uint32, err error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, nil, err
	}
	out := map[string]json.RawMessage{}
	if m, ok := in["model"]; ok {
		out["model"] = m
	}
	switch {
	case len(in["messages"]) > 0:
		out["messages"] = in["messages"]
		out["add_generation_prompt"] = json.RawMessage("true")
		for _, k := range []string{"add_generation_prompt", "continue_final_message", "chat_template_kwargs", "tools"} {
			if v, ok := in[k]; ok {
				out[k] = v
			}
		}
	case len(in["prompt"]) > 0:
		var ids []uint32
		if json.Unmarshal(in["prompt"], &ids) == nil {
			return nil, ids, nil
		}
		var s string
		if json.Unmarshal(in["prompt"], &s) != nil {
			return nil, nil, errors.New("prompt is neither text nor token IDs")
		}
		out["prompt"] = in["prompt"]
	default:
		return nil, nil, errNoPrompt
	}
	req, err = json.Marshal(out)
	return req, nil, err
}

// Tokens returns the request's token IDs using backend b's /tokenize.
func (t *Tokenizer) Tokens(b *Backend, body []byte) ([]uint32, error) {
	req, direct, err := tokenizeBody(body)
	if err != nil || direct != nil {
		return direct, err
	}
	h := fnv.New64a()
	h.Write(req)
	key := h.Sum64()

	t.mu.Lock()
	if ids, ok := t.cache[key]; ok {
		t.mu.Unlock()
		return ids, nil
	}
	t.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), t.timeout)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL+"/tokenize", bytes.NewReader(req))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if b.apiKey != "" {
		hr.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	resp, err := t.client.Do(hr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tokenize on %s: HTTP %d", b.Name, resp.StatusCode)
	}
	var out struct {
		Tokens []uint32 `json:"tokens"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}

	t.mu.Lock()
	if _, ok := t.cache[key]; !ok {
		t.cache[key] = out.Tokens
		t.order = append(t.order, key)
		if len(t.order) > t.limit {
			delete(t.cache, t.order[0])
			t.order = t.order[1:]
		}
	}
	t.mu.Unlock()
	return out.Tokens, nil
}
