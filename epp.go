package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"strconv"
	"strings"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// Endpoint picker protocol (Gateway API Inference Extension, proposal 004).
// The picker names the chosen pod in BOTH a request header and Envoy dynamic
// metadata, with the same value; the gateway forwards the request there.
const (
	eppDestinationKey       = "x-gateway-destination-endpoint"
	eppServedKey            = "x-gateway-destination-endpoint-served"
	eppDestinationNamespace = "envoy.lb"
	eppSubsetNamespace      = "envoy.lb.subset_hint"
	eppSubsetKey            = "x-gateway-destination-endpoint-subset"

	// Debug headers added to the upstream request so a model server's access
	// log shows why it was picked.
	eppBackendHeader = "x-loxy-backend"
	eppReasonHeader  = "x-loxy-route"

	// eppChunkLimit keeps each streamed body chunk we send back under the 64 KiB
	// some Envoy builds allow per message (same margin as the reference picker).
	eppChunkLimit = 62000
)

// EndpointPicker is the ext_proc server. Each gRPC stream carries exactly one
// HTTP request, so the stream's lifetime is the request's lifetime: the
// backend slot reserved when we pick is released when the stream ends, which
// keeps inflight counts (and therefore load-aware routing) accurate.
//
// The gateway must use ext_proc processing mode FULL_DUPLEX_STREAMED for the
// request body, as the Inference Extension requires: we hold the headers
// response until the whole body has arrived (the model and prompt are in the
// body), then answer headers and echo the body back.
type EndpointPicker struct {
	extprocv3.UnimplementedExternalProcessorServer
	sched   *Scheduler
	metrics *Metrics

	// fallbacks is how many next-best endpoints follow the primary in the
	// destination list ("a,b,c"). If the primary is unreachable, a gateway
	// with retries walks on to them. Off by default: not every gateway parses
	// a list (agentgateway v1.8.1 rejects it). See EPPConfig.Fallbacks.
	fallbacks int
}

func NewEndpointPicker(sched *Scheduler, metrics *Metrics, fallbacks int) *EndpointPicker {
	return &EndpointPicker{sched: sched, metrics: metrics, fallbacks: max(fallbacks, 0)}
}

// eppRequest is one picked request, tracked until its stream ends.
type eppRequest struct {
	req       clientRequest
	slot      *Reservation
	backend   *Backend
	endpoints string // "primary,fallback,..." as sent to the gateway
	fellBack  bool   // the gateway reported a fallback endpoint served it
	reason    string
	start     time.Time
	status    int // upstream HTTP status, from the response headers; 0 if unseen
}

// eppReject is an error the gateway turns into an HTTP response to the client.
type eppReject struct {
	code int
	msg  string
}

func (e *eppReject) Error() string { return e.msg }

func (e *EndpointPicker) Process(srv extprocv3.ExternalProcessor_ProcessServer) error {
	var (
		headers         map[string]string
		subset          []string
		hasSubset       bool
		body            []byte
		headersDeferred bool
		picked          *eppRequest
	)
	defer func() {
		if picked != nil {
			e.finish(picked)
		}
	}()

	for {
		in, err := srv.Recv()
		if err == io.EOF || status.Code(err) == codes.Canceled {
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Unknown, "receive: %v", err)
		}

		switch v := in.Request.(type) {
		case *extprocv3.ProcessingRequest_RequestHeaders:
			headers = headerMap(v.RequestHeaders.GetHeaders())
			subset, hasSubset = subsetHint(in.GetMetadataContext())
			if !v.RequestHeaders.GetEndOfStream() {
				// The body (model + prompt) is still coming: answer later.
				headersDeferred = true
				continue
			}
			// A request without a body (e.g. GET /v1/models): route on headers alone.
			p, rerr := e.pick(headers, nil, subset, hasSubset)
			if rerr != nil {
				return sendReject(srv, rerr)
			}
			picked = p
			if err := srv.Send(headersResponse(p)); err != nil {
				return err
			}

		case *extprocv3.ProcessingRequest_RequestBody:
			chunk := v.RequestBody.GetBody()
			if len(body)+len(chunk) > maxRequestBodyBytes {
				return sendReject(srv, &eppReject{413, "request body too large"})
			}
			body = append(body, chunk...)
			if !v.RequestBody.GetEndOfStream() {
				continue
			}

			// The gateway already announced this body's length, so a body with
			// router-only fields is refused rather than rewritten.
			if clean, err := stripTransferFields(body, headers["content-type"]); err != nil || !bytes.Equal(clean, body) {
				return sendReject(srv, &eppReject{400, "invalid JSON body or router-only field (kv_transfer_params)"})
			}
			if picked == nil {
				p, rerr := e.pick(headers, body, subset, hasSubset)
				if rerr != nil {
					return sendReject(srv, rerr)
				}
				picked = p
			}
			if headersDeferred {
				if err := srv.Send(headersResponse(picked)); err != nil {
					return err
				}
				headersDeferred = false
			}
			// Full-duplex mode: the gateway forwards only what we send back.
			for _, r := range bodyResponses(body, true, true) {
				if err := srv.Send(r); err != nil {
					return err
				}
			}
			body = nil

		case *extprocv3.ProcessingRequest_ResponseHeaders:
			if picked != nil {
				hm := headerMap(v.ResponseHeaders.GetHeaders())
				picked.status, _ = strconv.Atoi(hm[":status"])
				e.noteServed(picked, servedEndpoint(in.GetMetadataContext()))
			}
			resp := &extprocv3.ProcessingResponse{
				Response: &extprocv3.ProcessingResponse_ResponseHeaders{
					ResponseHeaders: &extprocv3.HeadersResponse{},
				},
			}
			if err := srv.Send(resp); err != nil {
				return err
			}

		case *extprocv3.ProcessingRequest_ResponseBody:
			eos := v.ResponseBody.GetEndOfStream()
			for _, r := range bodyResponses(v.ResponseBody.GetBody(), eos, false) {
				if err := srv.Send(r); err != nil {
					return err
				}
			}
			if eos && picked != nil {
				// Free the slot as soon as the last byte is out, not when the
				// gateway gets round to closing the stream.
				e.finish(picked)
				picked = nil
			}

		case *extprocv3.ProcessingRequest_RequestTrailers:
			if err := srv.Send(&extprocv3.ProcessingResponse{
				Response: &extprocv3.ProcessingResponse_RequestTrailers{RequestTrailers: &extprocv3.TrailersResponse{}},
			}); err != nil {
				return err
			}

		case *extprocv3.ProcessingRequest_ResponseTrailers:
			if err := srv.Send(&extprocv3.ProcessingResponse{
				Response: &extprocv3.ProcessingResponse_ResponseTrailers{ResponseTrailers: &extprocv3.TrailersResponse{}},
			}); err != nil {
				return err
			}
		}
	}
}

// pick runs the same scheduler the HTTP proxy uses and reserves a slot on the
// chosen backend. A subset hint from the gateway limits the choice to those
// endpoints; if none of them is eligible the protocol requires a 503.
func (e *EndpointPicker) pick(headers map[string]string, body []byte, subset []string, hasSubset bool) (*eppRequest, error) {
	req := classifyParts(headers[strings.ToLower(headerPriority)],
		headers[strings.ToLower(headerConversationID)], body, e.sched.prefixBytes())

	exclude := map[string]bool{}
	if hasSubset {
		allowed := make(map[string]bool, len(subset))
		for _, ep := range subset {
			allowed[ep] = true
		}
		for _, b := range e.sched.pool.All() {
			if !allowed[b.Endpoint()] {
				exclude[b.Name] = true
			}
		}
	}

	for {
		b, reason, err := e.sched.PickWithReason(req, exclude)
		if err != nil {
			slog.Warn("epp: no backend", "model", req.model, "err", err.Error())
			return nil, &eppReject{503, "no available backend"}
		}
		exclude[b.Name] = true
		if b.Endpoint() == "" {
			continue // unparseable URL; cannot be handed to the gateway
		}
		// Lost the race for the last slot: try the next best backend.
		slot, ok := e.sched.Reserve(b)
		if !ok {
			continue
		}
		e.metrics.IncRoute(reason)
		endpoints := []string{b.Endpoint()}
		for len(endpoints) <= e.fallbacks {
			fb, _, err := e.sched.PickWithReason(req, exclude)
			if err != nil {
				break
			}
			exclude[fb.Name] = true
			if ep := fb.Endpoint(); ep != "" {
				endpoints = append(endpoints, ep)
			}
		}
		return &eppRequest{req: req, slot: slot, backend: b, reason: reason,
			endpoints: strings.Join(endpoints, ","), start: time.Now()}, nil
	}
}

// noteServed handles the gateway's report of which endpoint actually served
// the request. If it is not the one we picked, the primary failed (most often
// a pod that just died): mark it down at once so no more traffic goes there
// before the next health check, and move the slot to the pod really serving.
func (e *EndpointPicker) noteServed(p *eppRequest, served string) {
	if served == "" || served == p.backend.Endpoint() {
		return
	}
	var actual *Backend
	for _, b := range e.sched.pool.All() {
		if b.Endpoint() == served {
			actual = b
			break
		}
	}
	slog.Warn("epp: primary endpoint failed, gateway used a fallback",
		"primary", p.backend.Name, "served", served)
	p.backend.setStatus(StatusDown) // passive health check; the health loop re-tests it
	e.metrics.IncRoute(RouteFallback)
	p.fellBack = true
	if actual == nil {
		return
	}
	p.slot.Release()
	slot, ok := e.sched.Reserve(actual)
	if !ok {
		// Already serving regardless of its cap: count it so load stays honest.
		actual.incInflight()
		slot = &Reservation{Backend: actual}
	}
	p.slot, p.backend = slot, actual
}

// servedEndpoint reads envoy.lb / x-gateway-destination-endpoint-served.
func servedEndpoint(md *corev3.Metadata) string {
	return md.GetFilterMetadata()[eppDestinationNamespace].GetFields()[eppServedKey].GetStringValue()
}

// finish releases the backend slot and records the outcome.
func (e *EndpointPicker) finish(p *eppRequest) {
	p.slot.Release()
	if p.status > 0 {
		e.metrics.IncRequest(p.backend.Name, p.status)
	}
	if p.status >= 200 && p.status < 300 {
		e.sched.RecordConversation(p.req, p.backend.Name)
	}
	slog.Info("epp request",
		"model", p.req.model,
		"backend", p.backend.Name,
		"route", p.reason,
		"fell_back", p.fellBack,
		"priority", p.req.priority.String(),
		"conversation_id", p.req.conversationID,
		"status", p.status,
		"latency_ms", time.Since(p.start).Milliseconds(),
	)
}

// headersResponse tells the gateway where to send the request.
func headersResponse(p *eppRequest) *extprocv3.ProcessingResponse {
	ep := p.endpoints
	set := func(k, v string) *corev3.HeaderValueOption {
		return &corev3.HeaderValueOption{Header: &corev3.HeaderValue{Key: k, RawValue: []byte(v)}}
	}
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extprocv3.HeadersResponse{
				Response: &extprocv3.CommonResponse{
					ClearRouteCache: true,
					HeaderMutation: &extprocv3.HeaderMutation{
						SetHeaders: []*corev3.HeaderValueOption{
							set(eppDestinationKey, ep),
							set(eppBackendHeader, p.backend.Name),
							set(eppReasonHeader, p.reason),
						},
					},
				},
			},
		},
		DynamicMetadata: &structpb.Struct{
			Fields: map[string]*structpb.Value{
				eppDestinationNamespace: structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						eppDestinationKey: structpb.NewStringValue(ep),
					},
				}),
			},
		},
	}
}

// bodyResponses echoes a body back in chunks, as full-duplex mode requires.
func bodyResponses(b []byte, eos, request bool) []*extprocv3.ProcessingResponse {
	wrap := func(chunk []byte, last bool) *extprocv3.ProcessingResponse {
		br := &extprocv3.BodyResponse{
			Response: &extprocv3.CommonResponse{
				BodyMutation: &extprocv3.BodyMutation{
					Mutation: &extprocv3.BodyMutation_StreamedResponse{
						StreamedResponse: &extprocv3.StreamedBodyResponse{Body: chunk, EndOfStream: last},
					},
				},
			},
		}
		if request {
			return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestBody{RequestBody: br}}
		}
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseBody{ResponseBody: br}}
	}
	if len(b) == 0 {
		return []*extprocv3.ProcessingResponse{wrap(b, eos)}
	}
	var out []*extprocv3.ProcessingResponse
	for start := 0; start < len(b); start += eppChunkLimit {
		end := min(start+eppChunkLimit, len(b))
		out = append(out, wrap(b[start:end], eos && end == len(b)))
	}
	return out
}

// sendReject answers the client directly (503 no backend, 413 too large) and
// ends the stream.
func sendReject(srv extprocv3.ExternalProcessor_ProcessServer, err error) error {
	var r *eppReject
	if !errors.As(err, &r) {
		r = &eppReject{500, err.Error()}
	}
	msg, _ := json.Marshal(map[string]string{"error": r.msg})
	return srv.Send(&extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status: &typev3.HttpStatus{Code: typev3.StatusCode(r.code)},
				Headers: &extprocv3.HeaderMutation{
					SetHeaders: []*corev3.HeaderValueOption{{
						Header: &corev3.HeaderValue{Key: "content-type", RawValue: []byte("application/json")},
					}},
				},
				Body: msg,
			},
		},
	})
}

// headerMap flattens Envoy headers into lowercase name → value.
func headerMap(h *corev3.HeaderMap) map[string]string {
	out := make(map[string]string, len(h.GetHeaders()))
	for _, hv := range h.GetHeaders() {
		v := string(hv.GetRawValue())
		if v == "" {
			v = hv.GetValue()
		}
		out[strings.ToLower(hv.GetKey())] = v
	}
	return out
}

// subsetHint reads the gateway's optional list of allowed endpoints. The value
// may be a comma-separated string or a list of strings.
func subsetHint(md *corev3.Metadata) ([]string, bool) {
	ns, ok := md.GetFilterMetadata()[eppSubsetNamespace]
	if !ok {
		return nil, false
	}
	v, ok := ns.GetFields()[eppSubsetKey]
	if !ok {
		return nil, false
	}
	var raw []string
	switch x := v.GetKind().(type) {
	case *structpb.Value_StringValue:
		raw = []string{x.StringValue}
	case *structpb.Value_ListValue:
		for _, item := range x.ListValue.GetValues() {
			raw = append(raw, item.GetStringValue())
		}
	}
	var out []string
	for _, s := range raw {
		for _, ep := range strings.Split(s, ",") {
			if ep = strings.TrimSpace(ep); ep != "" {
				out = append(out, ep)
			}
		}
	}
	return out, true
}

// gRPC health service names the Inference Extension's probes use.
const (
	healthLiveness  = "liveness"
	healthReadiness = "readiness"
	healthExtProc   = "envoy.service.ext_proc.v3.ExternalProcessor"
)

// runEndpointPicker serves the ext_proc API on the gRPC port and plaintext
// health checks on the health port until ctx is cancelled. Readiness follows
// the pool: SERVING once at least one backend is up.
func runEndpointPicker(ctx context.Context, cfg EPPConfig, picker *EndpointPicker, pool *BackendPool, drain time.Duration) error {
	var opts []grpc.ServerOption
	if cfg.tls() {
		cert, err := selfSignedCert()
		if err != nil {
			return fmt.Errorf("epp tls: %w", err)
		}
		opts = append(opts, grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		})))
	}

	hs := health.NewServer()
	hs.SetServingStatus(healthLiveness, healthpb.HealthCheckResponse_SERVING)
	setReady := func(ready bool) {
		st := healthpb.HealthCheckResponse_NOT_SERVING
		if ready {
			st = healthpb.HealthCheckResponse_SERVING
		}
		for _, svc := range []string{"", healthReadiness, healthExtProc} {
			hs.SetServingStatus(svc, st)
		}
	}
	setReady(false)

	srv := grpc.NewServer(opts...)
	extprocv3.RegisterExternalProcessorServer(srv, picker)
	healthpb.RegisterHealthServer(srv, hs)

	healthSrv := grpc.NewServer()
	healthpb.RegisterHealthServer(healthSrv, hs)

	lis, err := net.Listen("tcp", ":"+strconv.Itoa(cfg.grpcPort()))
	if err != nil {
		return fmt.Errorf("epp listen: %w", err)
	}
	hlis, err := net.Listen("tcp", ":"+strconv.Itoa(cfg.healthPort()))
	if err != nil {
		lis.Close()
		return fmt.Errorf("epp health listen: %w", err)
	}

	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			ready := false
			for _, b := range pool.All() {
				if b.Status() == StatusUp {
					ready = true
					break
				}
			}
			setReady(ready)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(lis) }()
	go func() { errc <- healthSrv.Serve(hlis) }()
	slog.Info("endpoint picker listening", "grpc_port", cfg.grpcPort(),
		"health_port", cfg.healthPort(), "tls", cfg.tls())

	select {
	case err := <-errc:
		srv.Stop()
		healthSrv.Stop()
		return err
	case <-ctx.Done():
	}

	// Each open stream is an in-flight request: let them finish, up to drain.
	hs.Shutdown()
	done := make(chan struct{})
	go func() { srv.GracefulStop(); close(done) }()
	select {
	case <-done:
	case <-time.After(drain):
		srv.Stop()
	}
	healthSrv.Stop()
	return nil
}

// selfSignedCert makes a throwaway certificate for the ext_proc port. Gateways
// talking to an endpoint picker use TLS but do not verify it, as with the
// reference picker; mount a real certificate behind a mesh if you need one.
func selfSignedCert() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{Organization: []string{"LoxyRouter"}},
		DNSNames:     []string{"loxy-router"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
