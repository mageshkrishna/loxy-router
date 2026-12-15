package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestModelListIsMerged(t *testing.T) {
	list := func(body string) string {
		return serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept-Encoding") == "br" {
				t.Error("client's Accept-Encoding reached the backend")
			}
			io.WriteString(w, body)
		})
	}
	p, bs := proxyTo(time.Second,
		list(`{"object":"list","data":[{"id":"qwen","max_model_len":8192},{"id":"shared"}]}`),
		list(`{"object":"list","data":[{"id":"shared"},{"id":"llama"},{"id":"hidden"}]}`),
		serve(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }),
		list(`{"data":[{"id":"down"}]}`))
	bs[0].Models = []string{"qwen:latest", "shared:latest"}
	bs[1].Models = []string{"shared:latest", "llama:latest"} // "hidden" is not routable
	bs[3].setStatus(StatusDown)

	get := func(path string) (int, map[string]json.RawMessage) {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Accept-Encoding", "br")
		rec := httptest.NewRecorder()
		p.ServeModelList(rec, r)
		var out map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v: %s", path, err, rec.Body)
		}
		return rec.Code, out
	}

	code, out := get("/v1/models")
	var data []struct {
		ID  string `json:"id"`
		Len int    `json:"max_model_len"`
	}
	json.Unmarshal(out["data"], &data)
	var ids []string
	for _, m := range data {
		ids = append(ids, m.ID)
	}
	if code != 200 || string(out["object"]) != `"list"` || !slices.Equal(ids, []string{"qwen", "shared", "llama"}) {
		t.Fatalf("got %d %v", code, ids)
	}
	if data[0].Len != 8192 {
		t.Error("engine's extra fields were dropped")
	}

	// Only vLLM here: nobody can answer Ollama's list.
	if code, _ := get("/api/tags"); code != 503 {
		t.Fatalf("/api/tags without Ollama: %d, want 503", code)
	}
	tags := serve(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"models":[]}`) })
	bs[0].Type, bs[0].URL = "ollama", tags
	if code, out := get("/api/tags"); code != 200 || string(out["models"]) != "[]" {
		t.Fatalf("empty Ollama: %d %s, want 200 []", code, out["models"])
	}
}
