package health

import (
	"context"
	"net/http"
	"strings"
	"time"
)

type Status string

const (
	Healthy   Status = "healthy"
	Unhealthy Status = "unhealthy"
)

type Target struct {
	ContainerName string
	Address       string
	Port          int
	Path          string
}

type Checker interface {
	Check(ctx context.Context, target Target) (Status, error)
}

type HTTPChecker struct {
	client *http.Client
	// fallback bounds a probe whose caller set no deadline. Zero leaves the
	// bound to the client.
	fallback time.Duration
}

// DefaultProbeTimeout bounds a single health probe when the caller supplies
// neither a client nor a deadline. Probes run while the agent holds reconcile
// and service locks, so a workload must never be able to stall them
// indefinitely.
const DefaultProbeTimeout = 5 * time.Second

// NewHTTPChecker probes with client. A nil client selects the hardened
// default, bounded by DefaultProbeTimeout.
func NewHTTPChecker(client *http.Client) *HTTPChecker {
	if client == nil {
		return NewBoundedHTTPChecker(DefaultProbeTimeout)
	}
	return &HTTPChecker{client: client}
}

// NewBoundedHTTPChecker probes with the hardened client. A deadline on the
// caller's context (a configured healthcheck timeout) governs the probe, even
// when it is longer than fallback; fallback applies only when there is none.
func NewBoundedHTTPChecker(fallback time.Duration) *HTTPChecker {
	return &HTTPChecker{client: NewHTTPClient(0), fallback: fallback}
}

// NewHTTPClient returns a client suitable for probing untrusted workloads
// from the root agent: it is bounded by timeout (zero leaves the bound to the
// request context), ignores proxy environment
// variables, and never follows redirects (a 3xx already counts as healthy,
// and following one would let a workload aim the agent at host-local
// services).
func NewHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *HTTPChecker) Check(ctx context.Context, target Target) (Status, error) {
	url := target.Address
	if strings.TrimSpace(url) == "" {
		return Unhealthy, nil
	}
	path := target.Path
	if path == "" {
		path = "/"
	}
	url = strings.TrimRight(url, "/") + "/" + strings.TrimLeft(path, "/")

	if _, bounded := ctx.Deadline(); !bounded && c.fallback > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.fallback)
		defer cancel()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Unhealthy, err
	}
	response, err := c.client.Do(request)
	if err != nil {
		return Unhealthy, nil
	}
	defer response.Body.Close()
	if response.StatusCode >= 200 && response.StatusCode < 400 {
		return Healthy, nil
	}
	return Unhealthy, nil
}
