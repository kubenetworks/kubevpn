package tunnel

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

const (
	accountShedding  uint64 = 1 << 62
	accountClosed    uint64 = 1 << 63
	accountBytesMask        = accountShedding - 1
)

type budgetDropReason uint8

const (
	budgetDropNone budgetDropReason = iota
	budgetDropClient
	budgetDropGlobal
)

type resourceBudgetConfig struct {
	clientHigh uint64
	clientLow  uint64
	globalHigh uint64
	globalLow  uint64
	grace      time.Duration
	enforce    bool
}

func defaultResourceBudgetConfig() resourceBudgetConfig {
	return resourceBudgetConfig{
		clientHigh: 16 << 20, clientLow: 12 << 20,
		globalHigh: 128 << 20, globalLow: 96 << 20,
		grace: config.KeepAliveTime * 3, enforce: true,
	}
}

type resourceAccount struct {
	key       string
	high, low uint64
	state     atomic.Uint64
	peak      atomic.Uint64

	// Timer state is protected by resourceController.timerMu, except expired,
	// which is atomic so an ordinary zero-charge refund can skip that mutex.
	// The packed atomic state above closes admission independently of callbacks.
	timer    graceTimer
	epoch    uint64
	retiring bool
	expired  atomic.Bool

	// Sampler-only state, protected by resourceController.sampleMu.
	reportedShedding  bool
	lastTransitionLog time.Time
}

func (a *resourceAccount) outstanding() uint64 { return a.state.Load() & accountBytesMask }

func (a *resourceAccount) updatePeak(bytes uint64) {
	for current := a.peak.Load(); bytes > current && !a.peak.CompareAndSwap(current, bytes); current = a.peak.Load() {
	}
}

type resourceController struct {
	cfg       resourceBudgetConfig
	drops     *datapathDrops
	global    *resourceAccount
	accounts  sync.Map
	timerMu   sync.Mutex
	sampleMu  sync.Mutex
	afterFunc func(time.Duration, func()) graceTimer
}

func newResourceController(cfg resourceBudgetConfig, drops *datapathDrops) *resourceController {
	if cfg.clientLow > cfg.clientHigh || cfg.globalLow > cfg.globalHigh ||
		cfg.globalHigh > accountBytesMask || cfg.clientHigh > accountBytesMask {
		panic("invalid resource budget configuration")
	}
	controller := &resourceController{cfg: cfg, drops: drops}
	controller.global = &resourceAccount{high: cfg.globalHigh, low: cfg.globalLow}
	controller.afterFunc = func(d time.Duration, fn func()) graceTimer { return time.AfterFunc(d, fn) }
	return controller
}

// reserveState atomically checks the account state and reserves bytes. Closing
// and shedding share the same word as the byte count, so account reclamation
// cannot race a successful reservation into a deleted generation.
func reserveState(account *resourceAccount, bytes uint64, enforce bool) bool {
	for {
		current := account.state.Load()
		used := current & accountBytesMask
		closed := current&accountClosed != 0
		overHigh := bytes > account.high || used > account.high-bytes
		overflow := bytes > accountBytesMask-used
		if closed || overflow {
			return false
		}
		if enforce && current&accountShedding != 0 {
			return false
		}
		if enforce && overHigh {
			// Drop an individually oversized packet without latching shedding when
			// current usage is already at or below low water. Otherwise a zero-byte
			// account could never make progress or recover.
			if used > account.low {
				account.state.Or(accountShedding)
			}
			return false
		}
		if account.state.CompareAndSwap(current, current+bytes) {
			account.updatePeak(used + bytes)
			return true
		}
	}
}

func refundState(account *resourceAccount, bytes uint64) uint64 {
	for {
		current := account.state.Load()
		used := current & accountBytesMask
		if used < bytes {
			panic(fmt.Sprintf("resource budget underflow: used=%d refund=%d", used, bytes))
		}
		remaining := used - bytes
		next := (current &^ accountBytesMask) | remaining
		if current&accountShedding != 0 && remaining <= account.low {
			next &^= accountShedding
		}
		if account.state.CompareAndSwap(current, next) {
			return remaining
		}
	}
}

func (c *resourceController) reserve(ctx context.Context, key string, bytes uint64) (*resourceAccount, budgetDropReason) {
	for {
		account := c.accountFor(key)
		reason := c.reserveAccount(ctx, account, bytes)
		if reason == budgetDropClient && account.state.Load()&accountClosed != 0 {
			continue
		}
		if reason != budgetDropNone {
			return nil, reason
		}
		return account, budgetDropNone
	}
}

// reserveAccount charges an already resolved client identity. Per-client
// gVisor stacks keep this pointer for their whole lifetime, avoiding a map
// lookup on every output packet.
func (c *resourceController) reserveAccount(ctx context.Context, account *resourceAccount, bytes uint64) budgetDropReason {
	if c.global.state.Load()&accountClosed != 0 {
		return budgetDropGlobal
	}
	if !reserveState(account, bytes, c.cfg.enforce) {
		c.report(ctx, dropBudgetClient, account.key)
		return budgetDropClient
	}
	if !reserveState(c.global, bytes, c.cfg.enforce) {
		c.refundClient(account, bytes)
		c.report(ctx, dropBudgetGlobal, "")
		return budgetDropGlobal
	}
	return budgetDropNone
}

func resolveBudgetAccount(conn net.Conn, controller *resourceController, key string) *resourceAccount {
	if controller == nil {
		return nil
	}
	if buffered, ok := conn.(*bufferedTCP); ok {
		return buffered.budgetAccountFor(controller, key)
	}
	return controller.accountFor(key)
}

func (c *resourceController) admitPacket(ctx context.Context, p *packet, key string) budgetDropReason {
	if c == nil {
		return budgetDropNone
	}
	return c.admitPacketAccount(ctx, p, c.accountFor(key))
}

func (c *resourceController) admitPacketAccount(ctx context.Context, p *packet, account *resourceAccount) budgetDropReason {
	if c == nil || account == nil || p.budgetController != nil {
		return budgetDropNone
	}
	bytes := uint64(len(p.data))
	if reason := c.reserveAccount(ctx, account, bytes); reason != budgetDropNone {
		return reason
	}
	p.attachBudget(c, account, bytes)
	return budgetDropNone
}

func (c *resourceController) refund(account *resourceAccount, bytes uint64) {
	refundState(c.global, bytes)
	if account != c.global {
		c.refundClient(account, bytes)
	}
}

func (c *resourceController) refundClient(account *resourceAccount, bytes uint64) {
	if refundState(account, bytes) != 0 || !account.expired.Load() {
		return
	}
	c.timerMu.Lock()
	if account.expired.Load() {
		c.closeDrainedAccountLocked(account)
	}
	c.timerMu.Unlock()
}

func (c *resourceController) report(ctx context.Context, reason int, key string) {
	if c.drops == nil {
		return
	}
	var peer net.IP
	if key != "" {
		peer = net.IP(key)
	}
	c.drops.report(ctx, reason, peer)
}

// sample emits transition logs outside packet hot paths. Drop counters remain
// available even when repeated state changes fall inside the 30-second log
// throttle window.
func (c *resourceController) sample(ctx context.Context, now time.Time) {
	c.sampleAccount(ctx, now, c.global)
	c.accounts.Range(func(_, value any) bool {
		c.sampleAccount(ctx, now, value.(*resourceAccount))
		return true
	})
}

func (c *resourceController) sampleAccount(ctx context.Context, now time.Time, account *resourceAccount) {
	shedding := account.state.Load()&accountShedding != 0
	c.sampleMu.Lock()
	if account.reportedShedding == shedding || (!account.lastTransitionLog.IsZero() && now.Sub(account.lastTransitionLog) < 30*time.Second) {
		c.sampleMu.Unlock()
		return
	}
	account.reportedShedding = shedding
	account.lastTransitionLog = now
	c.sampleMu.Unlock()

	scope, peer, event := "client", net.IP(account.key).String(), "recover"
	if account.key == "" {
		scope, peer = "global", "global"
	}
	if shedding {
		event = "enter_shedding"
	}
	fields := []any{scope, peer, event, account.outstanding(), account.peak.Load(), account.high, account.low}
	if shedding {
		plog.G(ctx).Warnf("datapath_budget scope=%s peer_tun_ip=%s state=%s current_bytes=%d peak_bytes=%d high_bytes=%d low_bytes=%d", fields...)
		return
	}
	plog.G(ctx).Debugf("datapath_budget scope=%s peer_tun_ip=%s state=%s current_bytes=%d peak_bytes=%d high_bytes=%d low_bytes=%d", fields...)
}

// accountFor returns the live account for key. New accounts discovered by data
// or output paths get an orphan grace timer; route registration instead uses
// activeAccount and never creates a spurious timer.
func (c *resourceController) accountFor(key string) *resourceAccount {
	for {
		if value, ok := c.accounts.Load(key); ok {
			account := value.(*resourceAccount)
			if account.state.Load()&accountClosed == 0 {
				return account
			}
			c.accounts.CompareAndDelete(key, account)
			continue
		}
		candidate := &resourceAccount{key: key, high: c.cfg.clientHigh, low: c.cfg.clientLow, retiring: true}
		actual, loaded := c.accounts.LoadOrStore(key, candidate)
		if loaded {
			account := actual.(*resourceAccount)
			if account.state.Load()&accountClosed == 0 {
				return account
			}
			c.accounts.CompareAndDelete(key, account)
			continue
		}
		c.timerMu.Lock()
		c.armAccountLocked(candidate)
		c.timerMu.Unlock()
		return candidate
	}
}

// activeAccount creates an account directly in the routed state, without an
// orphan timer. It is used only by route registration.
func (c *resourceController) activeAccount(key string) *resourceAccount {
	for {
		if value, ok := c.accounts.Load(key); ok {
			account := value.(*resourceAccount)
			if account.state.Load()&accountClosed == 0 {
				return account
			}
			c.accounts.CompareAndDelete(key, account)
			continue
		}
		candidate := &resourceAccount{key: key, high: c.cfg.clientHigh, low: c.cfg.clientLow}
		actual, loaded := c.accounts.LoadOrStore(key, candidate)
		if !loaded {
			return candidate
		}
		account := actual.(*resourceAccount)
		if account.state.Load()&accountClosed == 0 {
			return account
		}
		c.accounts.CompareAndDelete(key, account)
	}
}

func (c *resourceController) onRouteAdded(key string) {
	account := c.activeAccount(key)
	c.timerMu.Lock()
	defer c.timerMu.Unlock()
	account.epoch++
	account.retiring = false
	account.expired.Store(false)
	if account.timer != nil {
		account.timer.Stop()
		account.timer = nil
	}
}

func (c *resourceController) onRouteEmpty(key string) {
	value, ok := c.accounts.Load(key)
	if !ok {
		return
	}
	account := value.(*resourceAccount)
	c.timerMu.Lock()
	defer c.timerMu.Unlock()
	current, ok := c.accounts.Load(key)
	if !ok || current != account || account.state.Load()&accountClosed != 0 {
		return
	}
	account.retiring = true
	account.expired.Store(false)
	c.armAccountLocked(account)
}

func (c *resourceController) armAccountLocked(account *resourceAccount) {
	if account.timer != nil || !account.retiring || account.state.Load()&accountClosed != 0 {
		return
	}
	account.epoch++
	epoch := account.epoch
	account.timer = c.afterFunc(c.cfg.grace, func() { c.expireAccount(account, epoch) })
}

// closeDrainedAccountLocked closes only a zero-byte account with one CAS. If a
// producer reserves first, the close retries and leaves the account published.
func (c *resourceController) closeDrainedAccountLocked(account *resourceAccount) bool {
	for {
		current := account.state.Load()
		if current&accountBytesMask != 0 {
			return false
		}
		if current&accountClosed != 0 {
			c.accounts.CompareAndDelete(account.key, account)
			return true
		}
		if account.state.CompareAndSwap(current, current|accountClosed) {
			c.accounts.CompareAndDelete(account.key, account)
			return true
		}
	}
}

func (c *resourceController) expireAccount(expected *resourceAccount, epoch uint64) {
	c.timerMu.Lock()
	defer c.timerMu.Unlock()
	current, ok := c.accounts.Load(expected.key)
	if !ok || current != expected || expected.epoch != epoch || !expected.retiring {
		return
	}
	expected.timer = nil
	expected.expired.Store(true)
	c.closeDrainedAccountLocked(expected)
}

func (c *resourceController) close() {
	c.global.state.Or(accountClosed)
	c.accounts.Range(func(key, value any) bool {
		account := value.(*resourceAccount)
		c.timerMu.Lock()
		account.retiring = true
		account.expired.Store(true)
		account.epoch++
		if account.timer != nil {
			account.timer.Stop()
			account.timer = nil
		}
		account.state.Or(accountClosed)
		c.accounts.CompareAndDelete(key, account)
		c.timerMu.Unlock()
		return true
	})
}
