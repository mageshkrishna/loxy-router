package main

import (
	"bytes"
	"log/slog"
	"slices"
)

// hasExtraKeys reports whether the engine will key the request's blocks on more
// than its tokens: media content or a cache salt. The index can't match those
// blocks, so it must not conclude that nobody holds them. A quoted name in the
// prompt text is escaped in JSON and doesn't match.
func hasExtraKeys(body []byte) bool {
	for _, k := range []string{`"image_url"`, `"image_embeds"`, `"video_url"`, `"audio_url"`, `"input_audio"`, `"cache_salt"`} {
		if bytes.Contains(body, []byte(k)) {
			return true
		}
	}
	return false
}

// kvPick routes on the exact KV-cache index. It returns decided=false when it
// has no opinion (feature off, media or salted request, no reporting pods, tokenization failed, or the
// best holder is too busy), letting the hash-based prefix step run. It returns
// (nil, true) when every candidate reports events and none holds any of the
// prompt: then the least-loaded pod is the right choice, not a hash owner.
func (s *Scheduler) kvPick(req clientRequest, model string, candidates []*Backend) (b *Backend, decided bool) {
	if s.kv == nil || s.tok == nil || len(req.body) == 0 || hasExtraKeys(req.body) {
		return nil, false
	}
	var reporting []*Backend
	var names []string
	for _, c := range candidates {
		if s.kv.Reporting(c.Name) && s.isWarm(c, model) && s.isSafe(c) {
			reporting = append(reporting, c)
			names = append(names, c.Name)
		}
	}
	if len(reporting) == 0 {
		return nil, false
	}

	tokens, err := s.tok.Tokens(reporting[0], req.body)
	if err != nil || len(tokens) == 0 {
		if err != nil {
			slog.Debug("kv routing: tokenize failed, using hash", "err", err.Error())
		}
		return nil, false
	}
	matched := s.kv.Match(tokens, s.loraName(req, reporting), names)

	var best *Backend
	bestTokens := 0
	minLoad := int64(-1)
	for _, c := range reporting {
		l := s.load(c)
		if minLoad < 0 || l < minLoad {
			minLoad = l
		}
		m := matched[c.Name]
		if m > bestTokens || (m == bestTokens && m > 0 && best != nil && l < s.load(best)) {
			best, bestTokens = c, m
		}
	}
	if best == nil {
		// Nobody holds any of it. If all candidates report, that's a fact,
		// not a guess: let load-based scoring place it.
		return nil, len(reporting) == len(candidates)
	}
	// Same bound as prefix routing: a cache hit isn't worth a long queue.
	if s.load(best) > minLoad+int64(s.prefix.maxLoadSkew()) {
		return nil, false
	}
	return best, true
}

// loraName is the adapter name the engine tags this request's blocks with,
// or "" for the base model.
func (s *Scheduler) loraName(req clientRequest, pods []*Backend) string {
	for _, b := range pods {
		if st, ok := s.store.Get(b.Name); ok && st.hasAdapter(req.model) {
			return req.rawModel
		}
	}
	return ""
}

// loraBegin tracks an adapter request on b if model is one of b's adapters.
func (s *Scheduler) loraBegin(b *Backend, model string) func() {
	if st, ok := s.store.Get(b.Name); ok && st.hasAdapter(model) {
		return b.loraBegin(model)
	}
	return func() {}
}

// loraFilter narrows candidates for a LoRA adapter request, the way vLLM
// batches: requests for an adapter already loaded on a pod join its batch for
// almost nothing, while a pod whose adapter slots are all taken must drain a
// batch and swap adapters first. Among pods within max_load_skew of the
// least-loaded it keeps the best tier: adapter loaded, else a free adapter
// slot, else everyone. Load still bounds it, so a hot adapter spreads once its
// pods get busy. Returns the candidates unchanged for non-adapter models.
func (s *Scheduler) loraFilter(model string, candidates []*Backend) (out []*Backend, narrowed bool) {
	minLoad := int64(-1)
	adapter := false
	for _, c := range candidates {
		if st, ok := s.store.Get(c.Name); ok && st.hasAdapter(model) {
			adapter = true
		}
		if l := s.load(c); minLoad < 0 || l < minLoad {
			minLoad = l
		}
	}
	if !adapter {
		return candidates, false
	}
	var loaded, free []*Backend
	for _, c := range candidates {
		st, ok := s.store.Get(c.Name)
		if !ok || !st.hasAdapter(model) || s.load(c) > minLoad+s.prefix.maxLoadSkew() {
			continue
		}
		have := c.loadedLoRAs(st.ActiveLoRAs)
		switch {
		case slices.Contains(have, model):
			loaded = append(loaded, c)
		case st.MaxLoRAs == 0 || len(have) < st.MaxLoRAs:
			free = append(free, c)
		}
	}
	if len(loaded) > 0 {
		return loaded, len(loaded) < len(candidates)
	}
	if len(free) > 0 {
		return free, len(free) < len(candidates)
	}
	return candidates, false
}
