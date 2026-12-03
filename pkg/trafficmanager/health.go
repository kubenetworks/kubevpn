package trafficmanager

import (
	"sync"

	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

type Component string

const (
	VPN Component = "vpn"
	XDS Component = "xds"
	DNS Component = "dns"
)

type componentHealth struct {
	mu     sync.Mutex
	server *health.Server
	ready  map[Component]bool
}

func newHealth(server *health.Server) *componentHealth {
	if server == nil {
		server = health.NewServer()
	}
	server.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	return &componentHealth{server: server, ready: make(map[Component]bool)}
}

func (h *componentHealth) Server() *health.Server { return h.server }

func (h *componentHealth) Ready(component Component) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready[component] = true
	if h.ready[VPN] && h.ready[XDS] && h.ready[DNS] {
		h.server.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	}
}

func (h *componentHealth) NotServing() {
	h.mu.Lock()
	defer h.mu.Unlock()
	clear(h.ready)
	h.server.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
}
