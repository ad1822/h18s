package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// vpnStatus reports whether the VPN EC2 is usable. It needs no AWS access: the
// instance counts as running when headscale answers its health URL, and the
// ec2-start / ec2-stop Jobs mark the transitional states.
type vpnStatus struct {
	State string `json:"state"` // running | starting | stopping | stopped
	Error string `json:"error,omitempty"`
}

type vpnProbe struct {
	url      string
	startJob string
	stopJob  string

	client *http.Client

	mu       sync.Mutex
	cachedAt time.Time
	cachedUp bool
}

func newVPNProbe(url, startJob, stopJob string) *vpnProbe {
	return &vpnProbe{
		url:      url,
		startJob: startJob,
		stopJob:  stopJob,
		client:   &http.Client{Timeout: 3 * time.Second},
	}
}

// up probes the health URL, reusing the last result for a few seconds because
// the page polls every 3s and a stopped instance makes each probe time out.
func (p *vpnProbe) up(ctx context.Context) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.cachedAt) < 10*time.Second {
		return p.cachedUp
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	up := false
	if err == nil {
		if res, err := p.client.Do(req); err == nil {
			res.Body.Close()
			up = res.StatusCode == http.StatusOK
		}
	}
	p.cachedAt, p.cachedUp = time.Now(), up
	return up
}

func (s *server) vpnState(ctx context.Context) vpnStatus {
	p := s.vpn
	if starting, err := s.kube.jobActive(ctx, s.namespace, p.startJob); err != nil {
		return vpnStatus{State: "unknown", Error: err.Error()}
	} else if starting {
		return vpnStatus{State: "starting"}
	}
	if stopping, err := s.kube.jobActive(ctx, s.namespace, p.stopJob); err != nil {
		return vpnStatus{State: "unknown", Error: err.Error()}
	} else if stopping {
		return vpnStatus{State: "stopping"}
	}
	if p.up(ctx) {
		return vpnStatus{State: "running"}
	}
	return vpnStatus{State: "stopped"}
}

func (s *server) handleVPN(w http.ResponseWriter, r *http.Request) {
	if s.vpn == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "VPN_URL not set"})
		return
	}
	writeJSON(w, http.StatusOK, s.vpnState(r.Context()))
}
