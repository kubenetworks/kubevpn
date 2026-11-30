package tunnel

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestResourceBudgetHighLowWaterAndClientIsolation(t *testing.T) {
	controller := newResourceController(resourceBudgetConfig{
		clientHigh: 16 * 1024, clientLow: 8 * 1024,
		globalHigh: 128 * 1024, globalLow: 96 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}, nil)
	defer controller.close()
	flooderKey := string(net.IPv4(198, 18, 0, 2).To4())
	normalKey := string(net.IPv4(198, 18, 0, 3).To4())
	charges := make([]*resourceAccount, 0, 4)
	for i := 0; i < 4; i++ {
		account, reason := controller.reserve(context.Background(), flooderKey, 4*1024)
		if reason != budgetDropNone {
			t.Fatalf("reservation %d rejected: %v", i, reason)
		}
		charges = append(charges, account)
	}
	if _, reason := controller.reserve(context.Background(), flooderKey, 4*1024); reason != budgetDropClient {
		t.Fatalf("flood rejection reason=%v, want client", reason)
	}
	normal, reason := controller.reserve(context.Background(), normalKey, 4*1024)
	if reason != budgetDropNone {
		t.Fatalf("single flooder triggered global rejection: %v", reason)
	}
	controller.refund(normal, 4*1024)
	controller.refund(charges[0], 4*1024)
	if _, reason = controller.reserve(context.Background(), flooderKey, 4*1024); reason != budgetDropClient {
		t.Fatal("shedding ended above low water")
	}
	controller.refund(charges[1], 4*1024)
	controller.refund(charges[2], 4*1024)
	recovered, reason := controller.reserve(context.Background(), flooderKey, 4*1024)
	if reason != budgetDropNone {
		t.Fatal("account did not recover at low water")
	}
	controller.refund(recovered, 4*1024)
	controller.refund(charges[3], 4*1024)
	if controller.global.outstanding() != 0 {
		t.Fatalf("global outstanding=%d after refunds", controller.global.outstanding())
	}
}

func TestResourceBudgetOversizedReservationDoesNotLatchShedding(t *testing.T) {
	controller := newResourceController(resourceBudgetConfig{
		clientHigh: 16 * 1024, clientLow: 8 * 1024,
		globalHigh: 128 * 1024, globalLow: 96 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}, nil)
	defer controller.close()
	key := string(net.IPv4(198, 18, 0, 6).To4())
	if _, reason := controller.reserve(context.Background(), key, 32*1024); reason != budgetDropClient {
		t.Fatalf("oversized reservation reason=%v, want client", reason)
	}
	account := controller.accountFor(key)
	if account.outstanding() != 0 || account.state.Load()&accountShedding != 0 {
		t.Fatal("rejected oversized reservation latched shedding with no charged bytes")
	}
	charged, reason := controller.reserve(context.Background(), key, 4*1024)
	if reason != budgetDropNone {
		t.Fatalf("normal reservation after oversized drop failed: %v", reason)
	}
	controller.refund(charged, 4*1024)
}

func TestResourceBudgetGlobalLimitAndRecovery(t *testing.T) {
	cfg := resourceBudgetConfig{
		clientHigh: 64 * 1024, clientLow: 32 * 1024,
		globalHigh: 16 * 1024, globalLow: 12 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}
	controller := newResourceController(cfg, nil)
	accounts := make([]*resourceAccount, 0, 4)
	for i := 0; i < 4; i++ {
		key := string(net.IPv4(198, 18, 1, byte(i+1)).To4())
		account, reason := controller.reserve(context.Background(), key, 4*1024)
		if reason != budgetDropNone {
			t.Fatalf("reservation %d: %v", i, reason)
		}
		accounts = append(accounts, account)
	}
	if _, reason := controller.reserve(context.Background(), string(net.IPv4(198, 18, 1, 9).To4()), 4*1024); reason != budgetDropGlobal {
		t.Fatalf("reason=%v, want global", reason)
	}
	for _, account := range accounts {
		controller.refund(account, 4*1024)
	}
	recovered, reason := controller.reserve(context.Background(), string(net.IPv4(198, 18, 1, 10).To4()), 4*1024)
	if reason != budgetDropNone {
		t.Fatal("global account did not recover at low water")
	}
	controller.refund(recovered, 4*1024)
	controller.close()
}

func TestResourceBudgetAccountingOnlyDoesNotDrop(t *testing.T) {
	controller := newResourceController(resourceBudgetConfig{
		clientHigh: 16 * 1024, clientLow: 8 * 1024,
		globalHigh: 16 * 1024, globalLow: 12 * 1024,
		grace: config.KeepAliveTime * 3, enforce: false,
	}, nil)
	accounts := make([]*resourceAccount, 0, 5)
	for i := 0; i < 5; i++ {
		account, reason := controller.reserve(context.Background(), string(net.IPv4(198, 18, 2, 1).To4()), 4*1024)
		if reason != budgetDropNone {
			t.Fatalf("accounting-only reservation %d dropped: %v", i, reason)
		}
		accounts = append(accounts, account)
	}
	if got := controller.global.outstanding(); got != 20*1024 {
		t.Fatalf("global outstanding=%d, want %d", got, 20*1024)
	}
	for _, account := range accounts {
		controller.refund(account, 4*1024)
	}
	controller.close()
}

func TestResourceAccountGraceReconnectAndFinalReclaim(t *testing.T) {
	controller := newResourceController(resourceBudgetConfig{
		clientHigh: 16 * 1024, clientLow: 8 * 1024,
		globalHigh: 64 * 1024, globalLow: 32 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}, nil)
	scheduler := &lifetimeScheduler{timers: make(chan *lifetimeTimer, 8)}
	controller.afterFunc = scheduler.after
	key := string(net.IPv4(198, 18, 0, 44).To4())
	controller.onRouteAdded(key)
	account, reason := controller.reserve(context.Background(), key, 4*1024)
	if reason != budgetDropNone {
		t.Fatal(reason)
	}
	controller.onRouteEmpty(key)
	first := scheduler.next(t)
	first.fn()
	if current, ok := controller.accounts.Load(key); !ok || current != account {
		t.Fatal("grace removed an account with outstanding bytes")
	}
	controller.onRouteAdded(key)
	first.fn()
	if current, ok := controller.accounts.Load(key); !ok || current != account || account.expired {
		t.Fatal("stale grace callback retired reconnected account")
	}
	controller.onRouteEmpty(key)
	current := scheduler.next(t)
	controller.refund(account, 4*1024)
	if _, ok := controller.accounts.Load(key); !ok {
		t.Fatal("final refund bypassed grace and reclaimed account early")
	}
	current.fn()
	if _, ok := controller.accounts.Load(key); ok {
		t.Fatal("expired zero-charge account was not reclaimed")
	}
	replacement, reason := controller.reserve(context.Background(), key, 4*1024)
	if reason != budgetDropNone || replacement == account {
		t.Fatal("post-grace reservation did not create a fresh generation")
	}
	scheduler.next(t)
	controller.refund(replacement, 4*1024)
	controller.close()
}

func TestResourceBudgetDropReasonSlots(t *testing.T) {
	if len(dropReasonNames) != dropReasonCount {
		t.Fatalf("drop reason names=%d, want %d", len(dropReasonNames), dropReasonCount)
	}
	seen := make(map[string]bool, dropReasonCount)
	drops := &datapathDrops{}
	for reason := 0; reason < dropReasonCount; reason++ {
		name := dropReasonNames[reason]
		if name == "" || seen[name] {
			t.Fatalf("duplicate or empty drop reason %q at %d", name, reason)
		}
		seen[name] = true
		drops.report(context.Background(), reason, net.IPv4(198, 18, 0, 99).To4())
	}
	for reason := 0; reason < dropReasonCount; reason++ {
		if got := drops.counts[reason]; got != 1 {
			t.Fatalf("reason %d count=%d, want 1", reason, got)
		}
	}
}

func TestResourceAccountConcurrentAdmissionBounded(t *testing.T) {
	controller := newResourceController(resourceBudgetConfig{
		clientHigh: 16 * 1024, clientLow: 8 * 1024,
		globalHigh: 32 * 1024, globalLow: 16 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}, nil)
	var workers sync.WaitGroup
	errCh := make(chan error, 1)
	for worker := 0; worker < 16; worker++ {
		workers.Add(1)
		go func(worker int) {
			defer workers.Done()
			key := string(net.IPv4(198, 18, 3, byte(worker+1)).To4())
			for i := 0; i < 1000; i++ {
				account, reason := controller.reserve(context.Background(), key, 4*1024)
				if reason != budgetDropNone {
					continue
				}
				if account.outstanding() > account.high || controller.global.outstanding() > controller.global.high {
					select {
					case errCh <- fmt.Errorf("budget overshoot: client=%d global=%d", account.outstanding(), controller.global.outstanding()):
					default:
					}
				}
				controller.refund(account, 4*1024)
			}
		}(worker)
	}
	workers.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := controller.global.outstanding(); got != 0 {
		t.Fatalf("global outstanding=%d after workers", got)
	}
	controller.accounts.Range(func(_, value any) bool {
		if got := value.(*resourceAccount).outstanding(); got != 0 {
			t.Errorf("client outstanding=%d after workers", got)
		}
		return true
	})
	controller.close()
}
