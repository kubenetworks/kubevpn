package tunnel

import (
	"context"
	"errors"
)

// serverTransport is the traffic-manager (hub) half of the tun device. Packets read from the
// server's TUN are routed to the owning client connection via Router; packets that the gvisor
// stacks could not route locally arrive on Router.bridge.queue and are written back to the TUN.
type serverTransport struct {
	dev *tunDevice
	hub *Router
}

func newServerTransport(dev *tunDevice, hub *Router) *serverTransport {
	return &serverTransport{dev: dev, hub: hub}
}

func (t *serverTransport) label() string { return "[TUN]" }

func (t *serverTransport) routines() []namedRoutine {
	return []namedRoutine{
		{"server-route", t.routeTun},
		{"server-tcp-to-tun", t.routeTCPToTun},
	}
}

// routeOutbound hands a packet read from the TUN to the route goroutine. IP data sits at buf[3:]
// (pumpTun reserved buf[0:3] for the datagram length + type prefix), so routeTun can frame in place.
func (t *serverTransport) routeOutbound(ctx context.Context, packet *packet) {
	dstKey := string(packet.dst)
	if t.hub.hasRoute(dstKey) {
		if reason := t.hub.peers.resources.admitPacket(ctx, packet, dstKey); reason != budgetDropNone {
			packet.release()
			return
		}
	}
	packet.setType(packetTypeToGvisor)
	logIPPacket(ctx, "[TUN]", packet.ip())
	if !diagnosticEnqueue(ctx, t.dev.tunInbound, packet, t.dev.enqueueStage) {
		packet.release()
	}
}

// routeTun drains tunInbound and dispatches each packet to its destination's
// independent worker (with dead-conn fallback inside WriteToRoute).
func (t *serverTransport) routeTun(ctx context.Context) {
	defer drainPacketChan(t.dev.tunInbound)
	// LIFO: stop and join dispatchers before draining the shared input queue.
	defer t.hub.routeTable.stopDispatchers()
	for {
		select {
		case packet := <-t.dev.tunInbound:
			if packet == nil {
				return
			}
			dstKey := string(packet.dst)
			err := t.hub.writer.dispatchFromTUN(ctx, dstKey, packet, &t.dev.drops)
			if errors.Is(err, errClientDispatchQueueFull) {
				t.dev.drops.report(ctx, dropDispatchQueueFull, packet.dst)
			} else {
				reportRouteWriteDrop(ctx, &t.dev.drops, err, packet.dst)
			}
			packet.release()
		case <-ctx.Done():
			return
		}
	}
}

// routeTCPToTun bridges packets that the gvisor stacks could not route locally (delivered on
// Router.bridge.queue) back to the server's TUN via tunOutbound.
func (t *serverTransport) routeTCPToTun(ctx context.Context) {
	stage := diagnosticStage(ctx, "tun_out_enqueue", "tun", -1, 0)
	defer stage.close()
	defer t.hub.bridge.stop()
	for {
		select {
		case packet := <-t.hub.bridge.queue:
			if packet == nil {
				return
			}
			if !diagnosticEnqueue(ctx, t.dev.tunOutbound, packet, stage) {
				packet.release()
				return
			}
		case <-ctx.Done():
			return
		}
	}
}
