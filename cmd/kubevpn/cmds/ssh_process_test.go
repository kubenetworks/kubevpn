package cmds

import (
	"context"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestSSHProcessCleanupClosesConnectionsBeforeTerminalRestore(t *testing.T) {
	process := lifecycle.StartProcess(lifecycle.ResourceKey{Kind: lifecycle.KindProcessSession, ID: "ssh-test"})
	var events []string
	if err := registerSSHTerminalCleanup(process, func() error {
		events = append(events, "restore")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	mainRawConn, mainPeer := net.Pipe()
	defer mainPeer.Close()
	mainConn := &eventCloseConn{Conn: mainRawConn, events: &events, name: "main"}
	if err := registerSSHConnectionCleanup(process, "main", mainConn); err != nil {
		t.Fatal(err)
	}
	resizeRawConn, resizePeer := net.Pipe()
	defer resizePeer.Close()
	resizeConn := &eventCloseConn{Conn: resizeRawConn, events: &events, name: "resize"}
	if err := registerSSHConnectionCleanup(process, "resize", resizeConn); err != nil {
		t.Fatal(err)
	}

	blocked := make(chan struct{}, 2)
	go func() {
		_, _ = mainConn.Read(make([]byte, 1))
		blocked <- struct{}{}
	}()
	go func() {
		_, _ = resizeConn.Read(make([]byte, 1))
		blocked <- struct{}{}
	}()

	if err := process.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"resize", "main", "restore"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("cleanup order=%v, want %v", events, want)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-blocked:
		case <-time.After(time.Second):
			t.Fatal("SSH connection reader remained blocked")
		}
	}
}

type eventCloseConn struct {
	net.Conn
	events *[]string
	name   string
}

func (c *eventCloseConn) Close() error {
	*c.events = append(*c.events, c.name)
	return c.Conn.Close()
}
