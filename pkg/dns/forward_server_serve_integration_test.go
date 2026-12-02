package dns

import (
	"context"
	"net"
	"testing"
	"time"

	miekgdns "github.com/miekg/dns"
)

func TestIntegration_ServeAnswersAndStopsOnCancel(t *testing.T) {
	host, port, _ := startMockUpstream(t, func(w miekgdns.ResponseWriter, r *miekgdns.Msg) {
		m := new(miekgdns.Msg)
		m.SetReply(r)
		rr, _ := miekgdns.NewRR("example.test. 30 IN A 10.0.0.8")
		m.Answer = []miekgdns.RR{rr}
		_ = w.WriteMsg(m)
	})
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, conn, &miekgdns.ClientConfig{Servers: []string{host}, Port: port}, nil)
	}()
	client := &miekgdns.Client{Net: "udp", Timeout: time.Second}
	query := new(miekgdns.Msg)
	query.SetQuestion("example.test.", miekgdns.TypeA)
	response, _, err := client.Exchange(query, conn.LocalAddr().String())
	if err != nil {
		t.Fatalf("DNS exchange: %v", err)
	}
	if response == nil || len(response.Answer) != 1 {
		t.Fatalf("DNS exchange response=%v", response)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not stop after cancellation")
	}
}
