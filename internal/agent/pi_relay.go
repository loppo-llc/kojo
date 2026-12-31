package agent

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/customapi"
)

type piRelayKind string

const (
	piRelayAnthropic piRelayKind = "anthropic"
	piRelayGoogle    piRelayKind = "google"
	piRelayCustom    piRelayKind = "custom"
)

const (
	piAnthropicUpstream = "https://api.anthropic.com"
	piGoogleUpstream    = "https://generativelanguage.googleapis.com/v1beta"
)

// piLocalRelay exposes an operator-credentialed upstream API on a random
// loopback port so the Pi subprocess (and any bash/MCP children it spawns)
// never sees the real API key.
type piLocalRelay struct {
	URL       string
	server    *http.Server
	done      chan struct{}
	closeIdle func()
	closeOnce sync.Once
}

func (r *piLocalRelay) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		_ = r.server.Close()
		if r.closeIdle != nil {
			r.closeIdle()
		}
	})
}

// startPiRelay starts a loopback reverse proxy to upstreamURL, injecting the
// real API key according to kind and rejecting upstream redirects so the key
// can never be forwarded to another origin.
//
// For local custom presets (PortConfigurable == true), the upstream dialer is
// pinned to loopback/Tailscale addresses via customapi.NewLocalOrTailnetClient.
func startPiRelay(ctx context.Context, kind piRelayKind, upstreamURL, apiKey string, localOnly bool) (*piLocalRelay, error) {
	target, err := url.Parse(upstreamURL)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return nil, fmt.Errorf("pi relay: invalid upstream URL %q", upstreamURL)
	}

	var transport http.RoundTripper
	var closeIdle func()
	if localOnly {
		client, err := customapi.NewLocalOrTailnetClient(ctx, upstreamURL, 0)
		if err != nil {
			return nil, fmt.Errorf("pi relay: %w", err)
		}
		transport = client.Transport
		closeIdle = client.CloseIdleConnections
	} else {
		tr := &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        10,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
		}
		transport = tr
		closeIdle = tr.CloseIdleConnections
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		if closeIdle != nil {
			closeIdle()
		}
		return nil, fmt.Errorf("pi relay listen: %w", err)
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = target.Host
		// Strip any caller-supplied credential headers before injecting the
		// real operator key.
		req.Header.Del("Authorization")
		req.Header.Del("X-Api-Key")
		req.Header.Del("X-Goog-Api-Key")
		switch kind {
		case piRelayAnthropic:
			if apiKey != "" {
				req.Header.Set("x-api-key", apiKey)
			}
		case piRelayGoogle:
			// Also strip any ?key= query parameter if the SDK ever appends one.
			if q := req.URL.Query(); q.Has("key") {
				q.Del("key")
				req.URL.RawQuery = q.Encode()
			}
			if apiKey != "" {
				req.Header.Set("x-goog-api-key", apiKey)
			}
		case piRelayCustom:
			if apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
		}
	}
	proxy.Transport = transport
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return fmt.Errorf("pi relay: upstream redirect refused: HTTP %d", resp.StatusCode)
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, proxyErr error) {
		http.Error(w, proxyErr.Error(), http.StatusBadGateway)
	}

	relay := &piLocalRelay{
		URL:       "http://" + listener.Addr().String(),
		done:      make(chan struct{}),
		closeIdle: closeIdle,
	}
	relay.server = &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = relay.server.Serve(listener)
		close(relay.done)
	}()
	go func() {
		select {
		case <-ctx.Done():
			relay.Close()
		case <-relay.done:
		}
	}()
	return relay, nil
}
