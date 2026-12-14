package main

import "log/slog"

// kvPick routes on the exact KV-cache index. It returns decided=false when it
// has no opinion (feature off, no reporting pods, tokenization failed, or the
// best holder is too busy), letting the hash-based prefix step run. It returns
// (nil, true) when every candidate reports events and none holds any of the
// prompt: then the least-loaded pod is the right choice, not a hash owner.
func (s *Scheduler) kvPick(req clientRequest, model string, candidates []*Backend) (b *Backend, decided bool) {
	if s.kv == nil || s.tok == nil || len(req.body) == 0 {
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
