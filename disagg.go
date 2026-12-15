package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// Prefill/decode disaggregation (vLLM NixlConnector and compatible).
//
// Prompt processing (prefill) is compute-bound and bursty; token generation
// (decode) is memory-bandwidth-bound and steady. On one GPU a long prefill
// stalls every decode stream sharing it (the inter-token latency spikes). With
// separate pools each phase runs on hardware sized for it:
//
//  1. Prefill: send the request to a prefill backend with max_tokens=1 and
//     kv_transfer_params.do_remote_decode=true. vLLM computes the KV cache,
//     keeps it, and answers with kv_transfer_params saying where it lives.
//  2. Decode: send the original request, plus those kv_transfer_params, to a
//     decode backend. It pulls the KV blocks over NIXL (RDMA/TCP) instead of
//     recomputing them, and streams the answer to the client.
//
// The prefill backend is chosen with the full scheduler (exact KV / prefix
// routing applies: a prefill pod that already holds the prompt skips most of
// the work); the decode backend by load. If phase 1 fails the request is
// served whole by the decode backend: slower, never lost.

// pdPaths are the endpoints vLLM disaggregates.
var pdPaths = map[string]bool{"/v1/chat/completions": true, "/v1/completions": true}

// prefillBody rewrites a client body for phase 1.
func prefillBody(body []byte, transferID string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	m["kv_transfer_params"] = map[string]any{
		"do_remote_decode":  true,
		"do_remote_prefill": false,
		"remote_engine_id":  nil,
		"remote_block_ids":  nil,
		"remote_host":       nil,
		"remote_port":       nil,
		"transfer_id":       transferID,
	}
	m["stream"] = false
	m["max_tokens"] = 1
	if _, ok := m["max_completion_tokens"]; ok {
		m["max_completion_tokens"] = 1
	}
	// Not supported (or meaningless) for a 1-token prefill.
	delete(m, "stream_options")
	delete(m, "min_tokens")
	delete(m, "min_completion_tokens")
	return json.Marshal(m)
}

// decodeBody adds phase 1's kv_transfer_params to the client body.
func decodeBody(body []byte, params map[string]any, transferID string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	params["transfer_id"] = transferID
	m["kv_transfer_params"] = params
	return json.Marshal(m)
}

func newTransferID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "xfer-" + hex.EncodeToString(b[:])
}

var errNoPrefill = errors.New("no prefill backend")

// prefill runs phase 1 and returns the body for phase 2. ok=false means
// disaggregation doesn't apply or failed; serve the original body.
func (p *Proxy) prefill(r *http.Request, req clientRequest, body []byte) (out []byte, err error) {
	if !pdPaths[r.URL.Path] || r.Method != http.MethodPost {
		return nil, errNoPrefill
	}
	preq := req
	preq.phase = RolePrefill
	tried := map[string]bool{}
	for attempt := 0; attempt < 2; attempt++ {
		b, reason, perr := p.sched.PickWithReason(preq, tried)
		if perr != nil {
			if attempt == 0 {
				return nil, errNoPrefill // no prefill pool: plain serving
			}
			return nil, perr
		}
		tried[b.Name] = true
		slot, ok := p.sched.Reserve(b)
		if !ok {
			continue
		}
		xfer := newTransferID()
		pbody, berr := prefillBody(body, xfer)
		if berr != nil {
			slot.Release()
			return nil, berr
		}
		resp, at, ferr := p.send(r, b, pbody)
		if ferr != nil {
			slot.Release()
			err = ferr
			if r.Context().Err() != nil {
				return nil, ferr
			}
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		slot.Release()
		switch {
		case r.Context().Err() != nil:
			at.abandon()
			return nil, r.Context().Err()
		case rerr != nil:
			at.fail()
		default:
			at.succeed()
		}
		p.metrics.IncRequest(b.Name, resp.StatusCode)
		if rerr != nil || resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("prefill on %s: HTTP %d %v", b.Name, resp.StatusCode, rerr)
			continue
		}
		var pr struct {
			KVTransferParams map[string]any `json:"kv_transfer_params"`
		}
		if json.Unmarshal(data, &pr) != nil || len(pr.KVTransferParams) == 0 {
			// The backend isn't running a KV connector: there's nothing to
			// hand over, so decode recomputes the prompt.
			return nil, fmt.Errorf("prefill on %s returned no kv_transfer_params (is --kv-transfer-config set?)", b.Name)
		}
		p.metrics.IncRoute("prefill_" + reason)
		slog.Debug("prefill done", "backend", b.Name, "route", reason)
		return decodeBody(body, pr.KVTransferParams, xfer)
	}
	return nil, err
}

// ensureRequestID gives both phases one X-Request-Id, which vLLM uses to tie
// the prefill and decode halves of a request together in its logs.
func ensureRequestID(r *http.Request) {
	if strings.TrimSpace(r.Header.Get("X-Request-Id")) == "" {
		r.Header.Set("X-Request-Id", newTransferID()[5:])
	}
}
