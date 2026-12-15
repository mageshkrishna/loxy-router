package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
)

// eppHarness runs the endpoint picker on an in-memory gRPC connection and
// talks to it the way Envoy does.
type eppHarness struct {
	picker  *EndpointPicker
	pool    *BackendPool
	store   *StateStore
	sched   *Scheduler
	metrics *Metrics
	client  extprocv3.ExternalProcessorClient
}

func newEPPHarness(t *testing.T, n, maxConcurrent int) *eppHarness {
	t.Helper()
	var cfgs []BackendConfig
	for i := 0; i < n; i++ {
		ip := fmt.Sprintf("10.0.0.%d", i+1)
		cfgs = append(cfgs, BackendConfig{
			Name: ip + ":8000", URL: "http://" + ip + ":8000", Type: "vllm", MaxConcurrent: maxConcurrent,
		})
	}
	pool := NewBackendPool(cfgs, "")
	store := NewStateStore()
	for _, b := range pool.All() {
		b.setStatus(StatusUp)
		store.Set(b.Name, BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"qwen:latest"}})
	}
	sched := NewScheduler(pool, store, nil)
	metrics := NewMetrics()

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	picker := NewEndpointPicker(sched, metrics, 0)
	extprocv3.RegisterExternalProcessorServer(srv, picker)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &eppHarness{picker: picker, pool: pool, store: store, sched: sched, metrics: metrics,
		client: extprocv3.NewExternalProcessorClient(conn)}
}

func (h *eppHarness) open(t *testing.T) extprocv3.ExternalProcessor_ProcessClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	stream, err := h.client.Process(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func (h *eppHarness) totalInflight() int64 {
	var n int64
	for _, b := range h.pool.All() {
		n += b.Inflight()
	}
	return n
}

func reqHeaders(eos bool, md *corev3.Metadata, kv ...string) *extprocv3.ProcessingRequest {
	hm := &corev3.HeaderMap{}
	for i := 0; i+1 < len(kv); i += 2 {
		hm.Headers = append(hm.Headers, &corev3.HeaderValue{Key: kv[i], RawValue: []byte(kv[i+1])})
	}
	return &extprocv3.ProcessingRequest{
		Request:         &extprocv3.ProcessingRequest_RequestHeaders{RequestHeaders: &extprocv3.HttpHeaders{Headers: hm, EndOfStream: eos}},
		MetadataContext: md,
	}
}

func reqBody(b []byte, eos bool) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_RequestBody{RequestBody: &extprocv3.HttpBody{Body: b, EndOfStream: eos}},
	}
}

func respHeaders(status string) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extprocv3.HttpHeaders{
			Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte(status)}}},
		}},
	}
}

func respBody(b []byte, eos bool) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{Body: b, EndOfStream: eos}},
	}
}

func send(t *testing.T, s extprocv3.ExternalProcessor_ProcessClient, r *extprocv3.ProcessingRequest) {
	t.Helper()
	if err := s.Send(r); err != nil {
		t.Fatal(err)
	}
}

func recv(t *testing.T, s extprocv3.ExternalProcessor_ProcessClient) *extprocv3.ProcessingResponse {
	t.Helper()
	r, err := s.Recv()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// destination checks that a headers response names the endpoints in BOTH the
// header and the envoy.lb metadata, with the same value, and returns the
// primary (first) one.
func destination(t *testing.T, r *extprocv3.ProcessingResponse) string {
	t.Helper()
	return strings.Split(destinationList(t, r), ",")[0]
}

func destinationList(t *testing.T, r *extprocv3.ProcessingResponse) string {
	t.Helper()
	hr := r.GetRequestHeaders()
	if hr == nil {
		t.Fatalf("want a request-headers response, got %T", r.Response)
	}
	if !hr.GetResponse().GetClearRouteCache() {
		t.Fatal("headers response must clear the route cache")
	}
	var header string
	for _, h := range hr.GetResponse().GetHeaderMutation().GetSetHeaders() {
		if h.GetHeader().GetKey() == eppDestinationKey {
			header = string(h.GetHeader().GetRawValue())
		}
	}
	md := r.GetDynamicMetadata().GetFields()[eppDestinationNamespace].GetStructValue().GetFields()[eppDestinationKey].GetStringValue()
	if header == "" || header != md {
		t.Fatalf("destination header %q and metadata %q must be set and equal", header, md)
	}
	return header
}

// readBodyEcho collects streamed request-body chunks until end of stream.
func readBodyEcho(t *testing.T, s extprocv3.ExternalProcessor_ProcessClient) []byte {
	t.Helper()
	var out []byte
	for {
		r := recv(t, s)
		sr := r.GetRequestBody().GetResponse().GetBodyMutation().GetStreamedResponse()
		if sr == nil {
			t.Fatalf("want a streamed request-body response, got %T", r.Response)
		}
		if len(sr.GetBody()) > eppChunkLimit {
			t.Fatalf("chunk of %d bytes exceeds the %d limit", len(sr.GetBody()), eppChunkLimit)
		}
		out = append(out, sr.GetBody()...)
		if sr.GetEndOfStream() {
			return out
		}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// One full request in FULL_DUPLEX_STREAMED mode: headers are answered only
// after the whole body arrived, the body comes back unchanged, and the slot is
// held until the response body ends.
func TestEPPFullRequestLifecycle(t *testing.T) {
	h := newEPPHarness(t, 3, 4)
	s := h.open(t)
	body := []byte(chatBody("You are a helpful agent.", "hi"))

	send(t, s, reqHeaders(false, nil, ":path", "/v1/chat/completions", "content-type", "application/json"))
	send(t, s, reqBody(body[:10], false))
	send(t, s, reqBody(body[10:], true))

	ep := destination(t, recv(t, s))
	if b := h.pool.All(); !strings.HasPrefix(ep, "10.0.0.") || !strings.HasSuffix(ep, ":8000") || len(b) != 3 {
		t.Fatalf("unexpected endpoint %q", ep)
	}
	if got := readBodyEcho(t, s); !bytes.Equal(got, body) {
		t.Fatalf("echoed body differs:\n got %q\nwant %q", got, body)
	}
	if n := h.totalInflight(); n != 1 {
		t.Fatalf("inflight while the request runs = %d, want 1", n)
	}

	send(t, s, respHeaders("200"))
	if recv(t, s).GetResponseHeaders() == nil {
		t.Fatal("want a response-headers reply")
	}
	send(t, s, respBody([]byte(`{"choices":[]}`), true))
	if sr := recv(t, s).GetResponseBody().GetResponse().GetBodyMutation().GetStreamedResponse(); sr == nil || !sr.GetEndOfStream() {
		t.Fatal("response body must be echoed with end of stream")
	}
	eventually(t, "slot release", func() bool { return h.totalInflight() == 0 })
	s.CloseSend()

	if got := h.metrics.snapshot()[requestKey{backend: ep, status: 200}]; got != 1 {
		t.Fatalf("request metric for %s/200 = %d, want 1", ep, got)
	}
}

// The same system prompt must keep landing on the same pod (its prefix cache).
func TestEPPPrefixStickiness(t *testing.T) {
	h := newEPPHarness(t, 4, 0)
	seen := map[string]map[string]bool{}
	for _, agent := range []string{"agent A " + strings.Repeat("rules ", 50), "agent B", "agent C", "agent D"} {
		seen[agent] = map[string]bool{}
		for i := 0; i < 8; i++ {
			s := h.open(t)
			send(t, s, reqHeaders(false, nil))
			send(t, s, reqBody([]byte(chatBody(agent, "same question")), true))
			seen[agent][destination(t, recv(t, s))] = true
			readBodyEcho(t, s)
			s.CloseSend()
		}
		if len(seen[agent]) != 1 {
			t.Fatalf("prompt %.12q spread over %v, want one pod", agent, seen[agent])
		}
	}
	if got := h.metrics.routeSnapshot()[RoutePrefix]; got != 32 {
		t.Fatalf("prefix route decisions = %d, want 32", got)
	}
}

func TestEPPNoBackendIs503(t *testing.T) {
	h := newEPPHarness(t, 2, 0)
	for _, b := range h.pool.All() {
		b.setStatus(StatusDown)
	}
	s := h.open(t)
	send(t, s, reqHeaders(false, nil))
	send(t, s, reqBody([]byte(chatBody("x", "y")), true))
	ir := recv(t, s).GetImmediateResponse()
	if ir == nil || ir.GetStatus().GetCode() != 503 {
		t.Fatalf("want immediate 503, got %v", ir)
	}
}

func subsetMD(endpoints ...string) *corev3.Metadata {
	vals := make([]*structpb.Value, len(endpoints))
	for i, e := range endpoints {
		vals[i] = structpb.NewStringValue(e)
	}
	return &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{
		eppSubsetNamespace: {Fields: map[string]*structpb.Value{
			eppSubsetKey: structpb.NewListValue(&structpb.ListValue{Values: vals}),
		}},
	}}
}

func TestEPPSubsetHint(t *testing.T) {
	h := newEPPHarness(t, 4, 0)
	for i := 0; i < 10; i++ {
		s := h.open(t)
		send(t, s, reqHeaders(false, subsetMD("10.0.0.3:8000")))
		send(t, s, reqBody([]byte(chatBody(fmt.Sprintf("prompt %d", i), "q")), true))
		if ep := destination(t, recv(t, s)); ep != "10.0.0.3:8000" {
			t.Fatalf("subset allows only 10.0.0.3:8000, picked %s", ep)
		}
		readBodyEcho(t, s)
		s.CloseSend()
	}

	// A subset with no eligible pod must be a 503, per the protocol.
	s := h.open(t)
	send(t, s, reqHeaders(false, subsetMD("10.9.9.9:8000")))
	send(t, s, reqBody([]byte(chatBody("x", "y")), true))
	if ir := recv(t, s).GetImmediateResponse(); ir == nil || ir.GetStatus().GetCode() != 503 {
		t.Fatalf("want immediate 503 for an ineligible subset, got %v", ir)
	}
}

// A request without a body (GET /v1/models) is routed on its headers alone.
func TestEPPHeadersOnlyRequest(t *testing.T) {
	h := newEPPHarness(t, 2, 0)
	s := h.open(t)
	send(t, s, reqHeaders(true, nil, ":method", "GET", ":path", "/v1/models"))
	destination(t, recv(t, s))
	if n := h.totalInflight(); n != 1 {
		t.Fatalf("inflight = %d, want 1", n)
	}
	s.CloseSend()
	eventually(t, "slot release on stream close", func() bool { return h.totalInflight() == 0 })
}

// If the client or gateway goes away mid-request, the slot must still be freed.
func TestEPPReleasesSlotWhenStreamDies(t *testing.T) {
	h := newEPPHarness(t, 1, 2)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := h.client.Process(ctx)
	if err != nil {
		t.Fatal(err)
	}
	send(t, s, reqHeaders(false, nil))
	send(t, s, reqBody([]byte(chatBody("x", "y")), true))
	destination(t, recv(t, s))
	readBodyEcho(t, s)
	if h.totalInflight() != 1 {
		t.Fatal("slot not held during the request")
	}
	cancel()
	eventually(t, "slot release after cancel", func() bool { return h.totalInflight() == 0 })
}

// max_concurrent is a hard cap: with 1 pod capped at 2, a third concurrent
// request is turned away instead of overloading it.
func TestEPPRespectsMaxConcurrent(t *testing.T) {
	h := newEPPHarness(t, 1, 2)
	for i := 0; i < 2; i++ {
		s := h.open(t)
		send(t, s, reqHeaders(false, nil))
		send(t, s, reqBody([]byte(chatBody("x", "y")), true))
		destination(t, recv(t, s))
		readBodyEcho(t, s)
	}
	s := h.open(t)
	send(t, s, reqHeaders(false, nil))
	send(t, s, reqBody([]byte(chatBody("x", "y")), true))
	if ir := recv(t, s).GetImmediateResponse(); ir == nil || ir.GetStatus().GetCode() != 503 {
		t.Fatalf("third request on a full pod: want 503, got %v", ir)
	}
}

// Bodies larger than one chunk are reassembled, then echoed in chunks that fit
// Envoy's per-message limit.
func TestEPPLargeBodyIsChunked(t *testing.T) {
	h := newEPPHarness(t, 2, 0)
	body := []byte(chatBody(strings.Repeat("long system prompt ", 12000), "q")) // ~220 KB
	s := h.open(t)
	send(t, s, reqHeaders(false, nil))
	for off := 0; off < len(body); off += 50000 {
		end := min(off+50000, len(body))
		send(t, s, reqBody(body[off:end], end == len(body)))
	}
	destination(t, recv(t, s))
	if got := readBodyEcho(t, s); !bytes.Equal(got, body) {
		t.Fatalf("large body not echoed intact: got %d bytes, want %d", len(got), len(body))
	}
}

func TestSubsetHintParsing(t *testing.T) {
	md := &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{
		eppSubsetNamespace: {Fields: map[string]*structpb.Value{
			eppSubsetKey: structpb.NewStringValue("10.0.0.1:8000, 10.0.0.2:8000"),
		}},
	}}
	got, ok := subsetHint(md)
	if !ok || len(got) != 2 || got[1] != "10.0.0.2:8000" {
		t.Fatalf("comma-separated subset parsed as %v, %v", got, ok)
	}
	if _, ok := subsetHint(nil); ok {
		t.Fatal("no metadata must mean no subset")
	}
}

func servedMD(ep string) *corev3.Metadata {
	return &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{
		eppDestinationNamespace: {Fields: map[string]*structpb.Value{eppServedKey: structpb.NewStringValue(ep)}},
	}}
}

// The destination is a list: the primary, then the next-best pods, so a
// gateway can retry past a pod that died since the last health check.
func TestEPPReturnsFallbackEndpoints(t *testing.T) {
	h := newEPPHarness(t, 4, 0)
	h.picker.fallbacks = 2
	s := h.open(t)
	send(t, s, reqHeaders(false, nil))
	send(t, s, reqBody([]byte(chatBody("agent", "q")), true))
	list := strings.Split(destinationList(t, recv(t, s)), ",")
	if len(list) != 3 {
		t.Fatalf("destination list %v: want primary + 2 fallbacks", list)
	}
	seen := map[string]bool{}
	for _, ep := range list {
		if seen[ep] {
			t.Fatalf("duplicate endpoint in %v", list)
		}
		seen[ep] = true
	}
	// Only the primary holds a slot.
	if n := h.totalInflight(); n != 1 {
		t.Fatalf("inflight = %d, want 1", n)
	}
}

// When the gateway reports a fallback served the request, the failed primary
// is marked down at once and the slot moves to the pod actually serving.
// Default: exactly one endpoint, which every gateway can parse.
func TestEPPSingleEndpointByDefault(t *testing.T) {
	h := newEPPHarness(t, 4, 0)
	s := h.open(t)
	send(t, s, reqHeaders(false, nil))
	send(t, s, reqBody([]byte(chatBody("agent", "q")), true))
	if l := destinationList(t, recv(t, s)); strings.Contains(l, ",") {
		t.Fatalf("default destination must be a single endpoint, got %q", l)
	}
}

func TestEPPFallbackMarksPrimaryDown(t *testing.T) {
	h := newEPPHarness(t, 3, 0)
	h.picker.fallbacks = 2
	s := h.open(t)
	send(t, s, reqHeaders(false, nil))
	send(t, s, reqBody([]byte(chatBody("agent", "q")), true))
	list := strings.Split(destinationList(t, recv(t, s)), ",")
	readBodyEcho(t, s)
	primary, fallback := list[0], list[1]

	send(t, s, &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extprocv3.HttpHeaders{
			Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("200")}}},
		}},
		MetadataContext: servedMD(fallback),
	})
	recv(t, s)
	for _, b := range h.pool.All() {
		switch b.Endpoint() {
		case primary:
			if b.Status() != StatusDown || b.Inflight() != 0 {
				t.Fatalf("failed primary: status %s inflight %d, want down/0", b.Status(), b.Inflight())
			}
		case fallback:
			if b.Inflight() != 1 {
				t.Fatalf("serving fallback inflight %d, want 1", b.Inflight())
			}
		}
	}
	send(t, s, respBody(nil, true))
	recv(t, s)
	eventually(t, "slot release", func() bool { return h.totalInflight() == 0 })
	if got := h.metrics.routeSnapshot()[RouteFallback]; got != 1 {
		t.Fatalf("fallback route metric = %d, want 1", got)
	}
}

func TestEPPRefusesTransferParams(t *testing.T) {
	h := newEPPHarness(t, 1, 0)
	s := h.open(t)
	send(t, s, reqHeaders(false, nil))
	send(t, s, reqBody([]byte(`{"model":"m","messages":[],"kv_transfer_params":{"remote_host":"10.6.6.6"}}`), true))
	if ir := recv(t, s).GetImmediateResponse(); ir == nil || ir.GetStatus().GetCode() != 400 {
		t.Fatalf("want immediate 400, got %v", ir)
	}
	if n := h.totalInflight(); n != 0 {
		t.Fatalf("refused request holds %d slots", n)
	}
}
