//go:build linux

package network

import (
	"context"
	"testing"

	miekgdns "github.com/miekg/dns"
	tailscaledns "tailscale.com/net/dns"

	kubevpndns "github.com/wencaiwulue/kubevpn/v2/pkg/dns"
)

type recordingOSConfigurator struct {
	config tailscaledns.OSConfig
}

func (r *recordingOSConfigurator) SetDNS(config tailscaledns.OSConfig) error {
	r.config = config
	return nil
}

func (r *recordingOSConfigurator) SupportsSplitDNS() bool { return true }

func (r *recordingOSConfigurator) GetBaseConfig() (tailscaledns.OSConfig, error) {
	return tailscaledns.OSConfig{}, nil
}

func (r *recordingOSConfigurator) Close() error { return nil }

func TestScopeSearchDomainsSparseLinuxConfiguration(t *testing.T) {
	want := []string{"default.svc.cluster.local", "svc.cluster.local", "cluster.local"}
	for _, search := range [][]string{nil, {}} {
		recorder := &recordingOSConfigurator{}
		config := &kubevpndns.Config{OSConfigurator: recorder}
		clientConfig := &miekgdns.ClientConfig{
			Servers: []string{"10.96.0.10"},
			Search:  scopeSearchDomains(search, "default"),
		}
		if err := config.UseLibraryDNS(context.Background(), "tun-test", clientConfig); err != nil {
			t.Fatalf("configure Linux DNS from sparse search %v: %v", search, err)
		}
		if len(recorder.config.MatchDomains) != len(want) || len(recorder.config.SearchDomains) != len(want) {
			t.Fatalf("sparse search %v produced search=%v match=%v, want %v", search, recorder.config.SearchDomains, recorder.config.MatchDomains, want)
		}
		for i, domain := range want {
			if got := recorder.config.SearchDomains[i].WithoutTrailingDot(); got != domain {
				t.Errorf("SearchDomains[%d] = %q, want %q", i, got, domain)
			}
			if got := recorder.config.MatchDomains[i].WithoutTrailingDot(); got != domain {
				t.Errorf("MatchDomains[%d] = %q, want %q", i, got, domain)
			}
		}
	}
}
