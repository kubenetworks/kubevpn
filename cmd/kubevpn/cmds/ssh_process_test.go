package cmds

import (
	"context"
	"net"
	"reflect"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/terminal"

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

func TestSSHTerminalCloseBeforeMakeRawPreventsRawEntry(t *testing.T) {
	makeRawCalls := 0
	restoreCalls := 0
	terminalOwner := newSSHTerminalLifecycle(0, func(int) (*terminal.State, error) {
		makeRawCalls++
		return &terminal.State{}, nil
	}, func(int, *terminal.State) error {
		restoreCalls++
		return nil
	})
	process := lifecycle.StartProcess(lifecycle.ResourceKey{Kind: lifecycle.KindProcessSession, ID: "ssh-close-first"})
	if err := registerSSHTerminalCleanup(process, terminalOwner.restore); err != nil {
		t.Fatal(err)
	}

	if err := process.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := terminalOwner.makeRaw(); err != nil {
		t.Fatal(err)
	}
	if makeRawCalls != 0 || restoreCalls != 0 {
		t.Fatalf("MakeRaw calls=%d Restore calls=%d; close must prevent late raw entry", makeRawCalls, restoreCalls)
	}
}

func TestSSHTerminalCloseWaitsForMakeRawAndRestores(t *testing.T) {
	makeRawEntered := make(chan struct{})
	releaseMakeRaw := make(chan struct{})
	restoreCalls := 0
	terminalOwner := newSSHTerminalLifecycle(0, func(int) (*terminal.State, error) {
		close(makeRawEntered)
		<-releaseMakeRaw
		return &terminal.State{}, nil
	}, func(int, *terminal.State) error {
		restoreCalls++
		return nil
	})
	process := lifecycle.StartProcess(lifecycle.ResourceKey{Kind: lifecycle.KindProcessSession, ID: "ssh-close-during-raw"})
	if err := registerSSHTerminalCleanup(process, terminalOwner.restore); err != nil {
		t.Fatal(err)
	}

	makeRawDone := make(chan error, 1)
	go func() { makeRawDone <- terminalOwner.makeRaw() }()
	<-makeRawEntered
	closeDone := make(chan error, 1)
	go func() { closeDone <- process.Close(context.Background()) }()
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned while MakeRaw was in progress: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseMakeRaw)
	if err := <-makeRawDone; err != nil {
		t.Fatal(err)
	}
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	if restoreCalls != 1 {
		t.Fatalf("Restore calls=%d, want 1 after in-flight MakeRaw", restoreCalls)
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
