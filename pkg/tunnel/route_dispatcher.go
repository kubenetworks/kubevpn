package tunnel

import (
	"context"
	"errors"
	"net"
	"sync"

	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

const clientDispatchQueueSize = 32

var errClientDispatchQueueFull = errors.New("client dispatch queue is full")

type clientDispatcher struct {
	key       string
	writer    *routeWriter
	drops     *datapathDrops
	queue     chan *packet
	ctx       context.Context
	cancel    context.CancelFunc
	enqueueMu sync.RWMutex
	stage     *datapathStage
}

func newClientDispatcher(parent context.Context, key string, writer *routeWriter, drops *datapathDrops) *clientDispatcher {
	ctx, cancel := context.WithCancel(plog.WithField(parent, "peer_tun_ip", net.IP(key).String()))
	d := &clientDispatcher{
		key:    key,
		writer: writer,
		drops:  drops,
		queue:  make(chan *packet, clientDispatchQueueSize),
		ctx:    ctx,
		cancel: cancel,
	}
	d.stage = diagnosticStage(ctx, "route_dispatch", "tun_client", -1, 0)
	d.stage.setQueue(d.queue)
	d.stage.setPeer(net.IP(key))
	return d
}

// enqueue transfers one acquired reference to the dispatcher on success.
// The caller retains and releases its own reference in either outcome.
func (d *clientDispatcher) enqueue(pkt *packet) error {
	d.enqueueMu.RLock()
	defer d.enqueueMu.RUnlock()
	if err := d.ctx.Err(); err != nil {
		return err
	}
	pkt.acquire()
	select {
	case d.queue <- pkt:
		return nil
	case <-d.ctx.Done():
		pkt.release()
		return d.ctx.Err()
	default:
		pkt.release()
		return errClientDispatchQueueFull
	}
}

func (d *clientDispatcher) run() {
	defer netutil.HandleCrash()
	defer d.stage.close()
	defer func() {
		// Join in-flight non-blocking producers before the final drain. The
		// channel is never closed, so a canceled send cannot panic.
		d.enqueueMu.Lock()
		drainPacketChan(d.queue)
		d.enqueueMu.Unlock()
	}()
	for {
		select {
		case <-d.ctx.Done():
			return
		default:
		}
		select {
		case <-d.ctx.Done():
			return
		case pkt := <-d.queue:
			if pkt == nil {
				continue
			}
			token := d.stage.begin(1, pkt.length)
			usedConn, err := d.writer.writeToRoutePacket(d.ctx, d.key, pkt)
			d.stage.finish(token, 1, pkt.length, err == nil && d.ctx.Err() == nil)
			if err != nil {
				reportRouteWriteDrop(d.ctx, d.drops, err, pkt.dst)
			} else if plog.IsDebugEnabled(d.ctx) && usedConn != nil {
				plog.G(d.ctx).Debugf("[TUN] Routed %s -> %s via %s", pkt.src, pkt.dst, usedConn.RemoteAddr())
			}
			pkt.release()
		}
	}
}

// dispatchFromTUN is the only route-writer entry point used by shared routeTun.
// Dispatcher creation and lookup hold hub.mu; packet admission never waits.
func (w *routeWriter) dispatchFromTUN(ctx context.Context, dstKey string, pkt *packet, drops *datapathDrops) error {
	hub := w.table
	hub.mu.Lock()
	if hub.dispatchStopping {
		hub.mu.Unlock()
		return context.Canceled
	}
	list := hub.routes[dstKey]
	if list == nil {
		hub.mu.Unlock()
		return errNoRoute
	}
	d := list.dispatcher
	if d == nil {
		d = newClientDispatcher(ctx, dstKey, w, drops)
		list.dispatcher = d
		hub.dispatchWG.Add(1)
		go func() {
			defer hub.dispatchWG.Done()
			d.run()
		}()
	}
	hub.mu.Unlock()
	return d.enqueue(pkt)
}

// stopDispatchers prevents new workers, cancels current workers outside hub.mu,
// and joins both current and previously deleted route workers through dispatchWG.
func (hub *routeTable) stopDispatchers() {
	hub.mu.Lock()
	hub.dispatchStopping = true
	var dispatchers []*clientDispatcher
	for _, list := range hub.routes {
		if list.dispatcher != nil {
			dispatchers = append(dispatchers, list.dispatcher)
		}
	}
	hub.mu.Unlock()
	for _, d := range dispatchers {
		d.cancel()
	}
	hub.dispatchWG.Wait()
}
