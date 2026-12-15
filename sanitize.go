package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// transferFields tell an engine which host to pull KV cache from. Only the
// router may set them: from a client they would point a GPU server at any
// address the client likes.
var transferFields = []string{
	"kv_transfer_params", "ec_transfer_params", // vLLM
	"do_remote_prefill", "do_remote_decode",
	"bootstrap_host", "bootstrap_port", "bootstrap_room", // SGLang
}

// transferContainers are objects whose fields vLLM also reads as the above.
var transferContainers = []string{"vllm_xargs", "sampling_params", "extra_args"}

var errBadBody = errors.New("request body is not valid JSON")

// stripTransferFields removes transferFields from a client's JSON body and
// returns the body unchanged when there are none.
func stripTransferFields(body []byte, contentType string) ([]byte, error) {
	if !mayHoldTransferFields(body) || strings.HasPrefix(strings.ToLower(contentType), "multipart/") {
		return body, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		// We can't clean it, but Python's parser may be laxer than Go's.
		return nil, errBadBody
	}
	if !stripFields(m) {
		return body, nil
	}
	return json.Marshal(m)
}

// mayHoldTransferFields is the cheap check that spares most bodies a decode.
// It also says yes to spellings that hide a name from a byte search: \u
// escapes, and the UTF-16/32 and BOM forms Python's json accepts.
func mayHoldTransferFields(body []byte) bool {
	if bytes.Contains(body, []byte(`\u`)) || bytes.IndexByte(body, 0) >= 0 || bytes.HasPrefix(body, []byte("\xef\xbb\xbf")) {
		return true
	}
	for _, f := range transferFields {
		if bytes.Contains(body, []byte(f)) {
			return true
		}
	}
	return false
}

func stripFields(m map[string]json.RawMessage) (changed bool) {
	for _, f := range transferFields {
		if _, ok := m[f]; ok {
			delete(m, f)
			changed = true
		}
	}
	for _, c := range transferContainers {
		var inner map[string]json.RawMessage
		if json.Unmarshal(m[c], &inner) != nil || !stripFields(inner) {
			continue
		}
		if raw, err := json.Marshal(inner); err == nil {
			m[c] = raw
			changed = true
		}
	}
	return changed
}
