package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// EndpointSlice discovery: watch the Kubernetes API for the Service's
// EndpointSlices and route only to endpoints marked ready. This is what the
// gateway itself does, so LoxyRouter drops a terminating pod at the same
// moment the gateway does, instead of up to one DNS interval later (measured
// on kind with agentgateway: 1–12 failed requests per pod kill with DNS
// polling, none with the watch).
//
// It speaks plain HTTP to the API server (list, then watch from the list's
// resourceVersion), so it needs no client library: just a ServiceAccount
// allowed to get/list/watch endpointslices.

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

type kubeAPI struct {
	base      string // https://host:port
	namespace string // this pod's namespace
	client    *http.Client
	token     func() string // re-read per request: bound tokens rotate
}

func inClusterAPI() (*kubeAPI, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a Kubernetes pod (KUBERNETES_SERVICE_HOST unset)")
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("service account CA: no certificates")
	}
	ns, err := os.ReadFile(serviceAccountDir + "/namespace")
	if err != nil {
		return nil, fmt.Errorf("service account namespace: %w", err)
	}
	return &kubeAPI{
		base:      "https://" + net.JoinHostPort(host, port),
		namespace: strings.TrimSpace(string(ns)),
		client: &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
		token: func() string {
			b, _ := os.ReadFile(serviceAccountDir + "/token")
			return strings.TrimSpace(string(b))
		},
	}, nil
}

// serviceRef turns "name", "name.ns" or "name.ns.svc.cluster.local" into a
// Service name and namespace.
func serviceRef(service, defaultNS string) (name, ns string) {
	parts := strings.Split(service, ".")
	if len(parts) == 1 {
		return parts[0], defaultNS
	}
	return parts[0], parts[1]
}

type endpointSlice struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Endpoints []struct {
		Addresses  []string `json:"addresses"`
		Conditions struct {
			Ready *bool `json:"ready"` // nil means unknown: treat as ready
		} `json:"conditions"`
	} `json:"endpoints"`
}

type sliceList struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	} `json:"metadata"`
	Items []endpointSlice `json:"items"`
}

type watchEvent struct {
	Type   string          `json:"type"` // ADDED, MODIFIED, DELETED, BOOKMARK, ERROR
	Object json.RawMessage `json:"object"`
}

func readyIPs(slices map[string]endpointSlice) []string {
	var ips []string
	for _, s := range slices {
		for _, ep := range s.Endpoints {
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue // terminating or failing readiness
			}
			ips = append(ips, ep.Addresses...)
		}
	}
	return ips
}

// watchSlices lists then watches until ctx ends. It returns an error only if
// the API can't be used at all (so Run falls back to DNS); once it has
// worked, transient failures are retried with backoff.
func (d *Discoverer) watchSlices(ctx context.Context) error {
	api := d.kube
	if api == nil {
		var err error
		if api, err = inClusterAPI(); err != nil {
			return err
		}
	}
	name, ns := serviceRef(d.cfg.Service, api.namespace)
	path := "/apis/discovery.k8s.io/v1/namespaces/" + url.PathEscape(ns) + "/endpointslices"
	selector := "kubernetes.io/service-name=" + name

	worked := false
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		slices, rv, err := api.listSlices(ctx, path, selector)
		if err != nil {
			if !worked {
				return fmt.Errorf("list endpointslices for %s/%s: %w", ns, name, err)
			}
			slog.Warn("endpointslice list failed", "err", err.Error())
			sleepCtx(ctx, backoff)
			backoff = min(backoff*2, 10*time.Second)
			continue
		}
		if !worked {
			slog.Info("discovery watching endpointslices", "service", name, "namespace", ns)
		}
		worked, backoff = true, 500*time.Millisecond
		d.apply(readyIPs(slices))

		if err := api.watch(ctx, path, selector, rv, func(ev watchEvent) bool {
			switch ev.Type {
			case "ADDED", "MODIFIED", "DELETED":
				var s endpointSlice
				if json.Unmarshal(ev.Object, &s) != nil {
					return true
				}
				if ev.Type == "DELETED" {
					delete(slices, s.Metadata.Name)
				} else {
					slices[s.Metadata.Name] = s
				}
				d.apply(readyIPs(slices))
			case "ERROR": // e.g. 410 Gone: our resourceVersion expired; relist
				return false
			}
			return true
		}); err != nil && ctx.Err() == nil {
			slog.Debug("endpointslice watch ended", "err", err.Error())
		}
	}
	return nil
}

func (k *kubeAPI) get(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.base+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if t := k.token(); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
	}
	return resp, nil
}

func (k *kubeAPI) listSlices(ctx context.Context, path, selector string) (map[string]endpointSlice, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := k.get(ctx, path, url.Values{"labelSelector": {selector}})
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	var l sliceList
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		return nil, "", err
	}
	out := make(map[string]endpointSlice, len(l.Items))
	for _, s := range l.Items {
		out[s.Metadata.Name] = s
	}
	return out, l.Metadata.ResourceVersion, nil
}

// watch streams events until the server ends the watch (timeoutSeconds), the
// stream breaks, ctx ends, or fn returns false.
func (k *kubeAPI) watch(ctx context.Context, path, selector, rv string, fn func(watchEvent) bool) error {
	resp, err := k.get(ctx, path, url.Values{
		"labelSelector":   {selector},
		"watch":           {"true"},
		"resourceVersion": {rv},
		"timeoutSeconds":  {"300"},
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var ev watchEvent
		if err := dec.Decode(&ev); err != nil {
			return err
		}
		if !fn(ev) {
			return nil
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
