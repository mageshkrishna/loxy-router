package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// Request headers clients use to influence scheduling.
const (
	headerPriority       = "X-Priority"
	headerConversationID = "X-Conversation-Id"
)

// maxRequestBodyBytes caps how much of a request body the scheduler buffers in
// memory (it must buffer the whole body to replay it on retry). Without a cap a
// single huge request could OOM the process. 32 MB is ample for very long-context
// prompts while preventing abuse.
const maxRequestBodyBytes = 32 << 20

// clientRequest holds the scheduling-relevant attributes of an incoming
// request: the model (from the JSON body) plus the priority and conversation
// id (from headers). The model is normalized so tag/case differences collapse.
type clientRequest struct {
	model          string
	conversationID string
	priority       Priority
	prefixKey      uint64  // fingerprint of the prompt's leading bytes; 0 = none
	rawModel       string  // model as the client wrote it (LoRA adapter names are case-sensitive)
	body           []byte  // full JSON body, for tokenization (exact KV routing)
	tenant         string  // who sent it, for fair queuing ("" = default)
	cost           float64 // estimated tokens (prompt + answer), what fairness shares
	phase          string  // "prefill" picks among prefill backends; "" among generating ones
}

// defaultAnswerTokens is the assumed answer length when max_tokens is unset.
const defaultAnswerTokens = 256

// estimateCost approximates a request's work in tokens: about 4 bytes per
// prompt token, plus the answer budget. It only has to rank requests by size,
// so a byte count beats a tokenizer round-trip on every request.
func estimateCost(body []byte, maxTokens int) float64 {
	if maxTokens <= 0 {
		maxTokens = defaultAnswerTokens
	}
	return float64(len(body))/4 + float64(maxTokens)
}

// classify reads the routing attributes from r and returns the raw request body
// so it can be forwarded to a backend — and re-sent on a retry. r.Body is fully
// consumed and closed; callers forward the returned bytes instead. It returns an
// error if the body cannot be read fully (e.g. it exceeds a MaxBytesReader cap),
// so the caller can reject oversized requests instead of buffering them, or
// errBadBody if it can't be checked for router-only fields.
//
// prefixBytes is how much of the prompt to fingerprint for prefix-cache routing;
// 0 skips fingerprinting.
func classify(r *http.Request, prefixBytes int) (clientRequest, []byte, error) {
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return clientRequest{}, nil, err
		}
		if body, err = stripTransferFields(b, r.Header.Get("Content-Type")); err != nil {
			return clientRequest{}, nil, err
		}
	}
	req := classifyParts(r.Header.Get(headerPriority), r.Header.Get(headerConversationID), body, prefixBytes)
	return req, body, nil
}

// classifyParts builds the routing attributes from already-extracted header
// values and the full body. The HTTP proxy and the endpoint picker (which gets
// headers and body from Envoy, not an *http.Request) both use it.
func classifyParts(priority, conversationID string, body []byte, prefixBytes int) clientRequest {
	req := clientRequest{
		priority:       parsePriority(priority),
		conversationID: strings.TrimSpace(conversationID),
	}
	var payload promptPayload
	_ = json.Unmarshal(body, &payload) // a missing/!JSON body just yields an empty model.
	req.model = normalizeModel(payload.Model)
	req.rawModel = payload.Model
	req.prefixKey = prefixKey(payload, req.model, prefixBytes)
	req.body = body
	req.cost = estimateCost(body, max(payload.MaxTokens, payload.MaxCompletionTokens))
	return req
}
