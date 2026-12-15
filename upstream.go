package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Talking to backends: which headers cross the proxy, and what a failed or
// silent connection means.

// hopByHopHeaders describe one connection, not the request, so a proxy must
// not pass them on (RFC 9110 §7.6.1).
var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// copyHeaders adds src's end-to-end headers to dst.
func copyHeaders(dst, src http.Header) {
	skip := map[string]bool{}
	for _, h := range hopByHopHeaders {
		skip[h] = true
	}
	// Connection also names extra headers that are for this hop only.
	for _, v := range src.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			skip[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	for key, vals := range src {
		if skip[http.CanonicalHeaderKey(key)] {
			continue
		}
		for _, v := range vals {
			dst.Add(key, v)
		}
	}
}

// staleConnError is a request that failed because the backend had already
// closed the pooled connection it went out on. The backend is fine.
type staleConnError struct{ err error }

func (e *staleConnError) Error() string { return "stale pooled connection: " + e.err.Error() }
func (e *staleConnError) Unwrap() error { return e.err }

func closedByPeer(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		strings.Contains(err.Error(), "server closed idle connection") // net/http doesn't export this error
}

// maxStaleRetries bounds retries on the same backend after a stale connection.
const maxStaleRetries = 2

// send forwards the request to b and keeps b's health record: a refused
// connection marks it down at once, other failures count toward its breaker,
// and a stale connection or a client that left counts for nothing. On success
// the caller must end the returned attempt once it has read the body.
func (p *Proxy) send(r *http.Request, b *Backend, body []byte) (*http.Response, attempt, error) {
	at := b.breaker.begin()
	for retry := 0; ; retry++ {
		resp, err := p.forward(r, b, body)
		if err == nil {
			return resp, at, nil
		}
		if r.Context().Err() != nil {
			at.abandon()
			return nil, at, err
		}
		var stale *staleConnError
		if errors.As(err, &stale) && retry < maxStaleRetries {
			// Others in the pool are likely just as old.
			p.client.CloseIdleConnections()
			continue
		}
		at.fail()
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" && b.Status() == StatusUp {
			// Nothing is listening. The health loop brings it back.
			b.setStatus(StatusDown)
			slog.Warn("backend down", "backend", b.Name, "err", err.Error())
		}
		return nil, at, err
	}
}

func (p *Proxy) forward(r *http.Request, b *Backend, body []byte) (*http.Response, error) {
	targetURL := b.URL + r.URL.Path
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	var reused atomic.Bool
	ctx, cancel := context.WithCancel(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { reused.Store(i.Reused) },
	}))
	req, err := http.NewRequestWithContext(ctx, r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, err
	}
	copyHeaders(req.Header, r.Header)
	// Cookies belong to the site LoxyRouter is served from; engines have none.
	req.Header.Del("Cookie")
	if b.apiKey != "" {
		// The backend has its own credential: never leak the client's.
		req.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		cancel()
		if reused.Load() && closedByPeer(err) {
			return nil, &staleConnError{err}
		}
		return nil, err
	}
	resp.Body = &idleBody{ReadCloser: resp.Body, idle: p.streamIdle, cancel: cancel}
	return resp, nil
}

var errBackendSilent = errors.New("backend went silent mid-response")

// idleBody fails a read that waits longer than idle for the backend's next
// byte. There is no total limit, so long answers are fine, and time spent
// writing to a slow client isn't counted. idle <= 0 disables it.
type idleBody struct {
	io.ReadCloser
	idle   time.Duration
	cancel context.CancelFunc
	silent atomic.Bool
}

func (b *idleBody) Read(buf []byte) (int, error) {
	if b.idle <= 0 {
		return b.ReadCloser.Read(buf)
	}
	t := time.AfterFunc(b.idle, func() {
		b.silent.Store(true)
		b.cancel()
	})
	n, err := b.ReadCloser.Read(buf)
	t.Stop()
	if err != nil && err != io.EOF && b.silent.Load() {
		err = errBackendSilent
	}
	return n, err
}

func (b *idleBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// streamInterrupted is what clients are told. The real error can contain
// internal addresses, so it only goes to the log.
const streamInterrupted = "backend connection lost during streaming response"

// writeStreamError reports a failure after the status line is already sent, in
// the format the client is parsing. Plain JSON has no place for it; there the
// dropped connection is the only signal.
func writeStreamError(w http.ResponseWriter, path string) {
	h := w.Header()
	if h.Get("Content-Length") != "" || h.Get("Content-Encoding") != "" {
		return // extra plain bytes would corrupt the body
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	// The leading newlines end a record that was cut off part-way.
	switch {
	case strings.Contains(ct, "text/event-stream") && strings.HasSuffix(strings.TrimRight(path, "/"), "/v1/messages"):
		fmt.Fprintf(w, "\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":%q}}\n\n", streamInterrupted)
	case strings.Contains(ct, "text/event-stream"):
		fmt.Fprintf(w, "\n\ndata: {\"error\":{\"message\":%q,\"type\":\"api_error\",\"code\":\"upstream_stream_interrupted\"}}\n\n", streamInterrupted)
	case strings.Contains(ct, "ndjson"):
		fmt.Fprintf(w, "\n{\"error\":%q}\n", streamInterrupted)
	default:
		return
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
