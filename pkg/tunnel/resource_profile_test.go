package tunnel

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

const (
	resourceProfileEnable = "KUBEVPN_RESOURCE_PROFILE"
	resourceProfileDir    = "KUBEVPN_RESOURCE_PROFILE_DIR"
	resourceProfileRole   = "KUBEVPN_RESOURCE_PROFILE_ROLE"
	resourceProfileAddr   = "KUBEVPN_RESOURCE_PROFILE_ADDR"
	resourceProfileScene  = "KUBEVPN_RESOURCE_PROFILE_SCENE"
	resourceProfileIP     = "KUBEVPN_RESOURCE_PROFILE_IP"
	resourceProfileName   = "KUBEVPN_RESOURCE_PROFILE_NAME"
)

type resourceProfile struct {
	cpu     *os.File
	name    string
	started time.Time
}

func startResourceProfile(dir, name string) (*resourceProfile, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create profile directory: %w", err)
	}
	cpu, err := os.Create(filepath.Join(dir, name+".cpu.pprof"))
	if err != nil {
		return nil, fmt.Errorf("create cpu profile: %w", err)
	}
	if err = pprof.StartCPUProfile(cpu); err != nil {
		cpu.Close()
		return nil, fmt.Errorf("start cpu profile: %w", err)
	}
	return &resourceProfile{cpu: cpu, name: name, started: time.Now()}, nil
}

func (p *resourceProfile) stop(dir string) error {
	pprof.StopCPUProfile()
	if err := p.cpu.Close(); err != nil {
		return fmt.Errorf("close cpu profile: %w", err)
	}
	heap, err := os.Create(filepath.Join(dir, p.name+".heap.pprof"))
	if err != nil {
		return fmt.Errorf("create heap profile: %w", err)
	}
	if err = pprof.WriteHeapProfile(heap); err != nil {
		heap.Close()
		return fmt.Errorf("write heap profile: %w", err)
	}
	if err = heap.Close(); err != nil {
		return fmt.Errorf("close heap profile: %w", err)
	}
	goroutines, err := os.Create(filepath.Join(dir, p.name+".goroutine.txt"))
	if err != nil {
		return fmt.Errorf("create goroutine profile: %w", err)
	}
	if err = pprof.Lookup("goroutine").WriteTo(goroutines, 2); err != nil {
		goroutines.Close()
		return fmt.Errorf("write goroutine profile: %w", err)
	}
	if err = goroutines.Close(); err != nil {
		return fmt.Errorf("close goroutine profile: %w", err)
	}
	completed := time.Now()
	metadata := fmt.Sprintf("started=%s\ncompleted=%s\nduration=%s\n", p.started.Format(time.RFC3339Nano), completed.Format(time.RFC3339Nano), completed.Sub(p.started))
	if err = os.WriteFile(filepath.Join(dir, p.name+".meta.txt"), []byte(metadata), 0o644); err != nil {
		return fmt.Errorf("write profile metadata: %w", err)
	}
	return nil
}

func runResourceProfileServer(ctx context.Context) error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen for resource profile: %w", err)
	}
	defer listener.Close()
	hub := NewRouter()
	handler := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	handler.Start(ctx)
	var workers sync.WaitGroup
	var conns sync.Map
	defer func() {
		conns.Range(func(key, _ any) bool { _ = key.(net.Conn).Close(); return true })
		workers.Wait()
		hub.bridge.stop()
		handler.Close()
	}()
	defer func() {
		hub.peers.resources.accounts.Range(func(_, value any) bool {
			account := value.(*resourceAccount)
			fmt.Printf("resource_budget_account peer_tun_ip=%s current_bytes=%d peak_bytes=%d high_bytes=%d low_bytes=%d\n", net.IP(account.key), account.outstanding(), account.peak.Load(), account.high, account.low)
			return true
		})
		global := hub.peers.resources.global
		fmt.Printf("resource_budget_global current_bytes=%d peak_bytes=%d high_bytes=%d low_bytes=%d\n", global.outstanding(), global.peak.Load(), global.high, global.low)
		hub.peers.drops.mu.Lock()
		clientDrops := hub.peers.drops.counts[dropBudgetClient]
		globalDrops := hub.peers.drops.counts[dropBudgetGlobal]
		hub.peers.drops.mu.Unlock()
		fmt.Printf("resource_budget_drops client=%d global=%d\n", clientDrops, globalDrops)
	}()
	fmt.Printf("READY %s\n", listener.Addr())
	go func() {
		<-ctx.Done()
		listener.Close()
		conns.Range(func(key, _ any) bool { _ = key.(net.Conn).Close(); return true })
	}()
	for {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept resource profile connection: %w", acceptErr)
		}
		conns.Store(conn, struct{}{})
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer conns.Delete(conn)
			defer conn.Close()
			handler.Handle(ctx, conn)
		}()
	}
}

func runResourceProfileSink(ctx context.Context, t *testing.T, addr string, source net.IP) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("dial resource sink: %w", err)
	}
	defer conn.Close()
	sendFramedPacket(conn, packetTypeToGvisor, genEchoRequest(t, source.String(), config.RouterIP.String()))
	if err = conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return fmt.Errorf("set sink registration deadline: %w", err)
	}
	_, reply, err := readDatagram(conn)
	if err != nil {
		return fmt.Errorf("read sink registration echo: %w", err)
	}
	if len(reply) == 0 {
		return fmt.Errorf("empty sink registration echo")
	}
	if err = conn.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear sink registration deadline: %w", err)
	}
	fmt.Println("SINK READY")
	<-ctx.Done()
	return nil
}

func runResourceProfileClient(ctx context.Context, addr string, source net.IP, scenario string) error {
	if addr == "" || source == nil {
		return fmt.Errorf("client profile requires address and source IP")
	}
	for generation := 0; ctx.Err() == nil; generation++ {
		runCtx, cancel := context.WithCancel(ctx)
		var reconnectTimer *time.Timer
		if scenario == "reconnect" {
			reconnectTimer = time.AfterFunc(100*time.Millisecond, cancel)
		}
		osTun, tunEnd := net.Pipe()
		dev := &tunDevice{
			tun: tunEnd, tunInbound: make(chan *packet, MaxSize),
			tunOutbound: make(chan *packet, MaxSize), errChan: make(chan error, 1),
			addrsFn: func() (net.IP, net.IP, net.IP) { return source, nil, nil },
		}
		forward := (testDialer{Addr: addr, MaxRetries: 20, Transporter: testTCPTransport{}, Connector: testConnector{}}).config()
		transport := newClientTransport(dev, forward, &HeartbeatStats{})
		dev.transport = transport
		var workers sync.WaitGroup
		for _, routine := range dev.routines() {
			workers.Add(1)
			go func(fn func(context.Context)) { defer workers.Done(); fn(runCtx) }(routine.fn)
		}
		drainDone := make(chan struct{})
		go func() { _, _ = io.Copy(io.Discard, osTun); close(drainDone) }()
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			payloadSize := 1200
			if scenario == "flood" {
				payloadSize = 60_000
			}
			destination := config.RouterIP
			if scenario == "flood" {
				destination = net.IPv4(198, 18, 0, 99).To4()
			}
			ip := buildIPv4Packet(source, destination, make([]byte, payloadSize))
			for runCtx.Err() == nil {
				if _, err := osTun.Write(ip); err != nil {
					return
				}
				if scenario != "flood" {
					time.Sleep(10 * time.Millisecond)
				}
			}
		}()
		<-runCtx.Done()
		osTun.Close()
		tunEnd.Close()
		<-drainDone
		workers.Wait()
		<-writeDone
		transport.close()
		cancel()
		if reconnectTimer != nil {
			reconnectTimer.Stop()
		}
		if scenario != "reconnect" {
			return nil
		}
	}
	return nil
}

func TestResourceProfileHelper(t *testing.T) {
	role := os.Getenv(resourceProfileRole)
	if role == "" {
		t.Skip("not a resource-profile helper process")
	}
	dir := os.Getenv(resourceProfileDir)
	scenario := os.Getenv(resourceProfileScene)
	silenceDataPlaneLogs()
	name := os.Getenv(resourceProfileName)
	if name == "" {
		name = role
	}
	profile, err := startResourceProfile(dir, scenario+"-"+name)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	switch role {
	case "server":
		err = runResourceProfileServer(ctx)
	case "client":
		err = runResourceProfileClient(ctx, os.Getenv(resourceProfileAddr), net.ParseIP(os.Getenv(resourceProfileIP)).To4(), scenario)
	case "sink":
		err = runResourceProfileSink(ctx, t, os.Getenv(resourceProfileAddr), net.ParseIP(os.Getenv(resourceProfileIP)).To4())
	default:
		err = fmt.Errorf("unknown resource profile role %q", role)
	}
	if stopErr := profile.stop(dir); stopErr != nil && err == nil {
		err = stopErr
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestResourceProfileSuite(t *testing.T) {
	if os.Getenv(resourceProfileEnable) == "" || os.Getenv(resourceProfileDir) == "" {
		t.Skip("set KUBEVPN_RESOURCE_PROFILE=1 and KUBEVPN_RESOURCE_PROFILE_DIR to collect profiles")
	}
	for _, scenario := range []string{"idle", "reconnect", "flood"} {
		t.Run(scenario, func(t *testing.T) {
			dir := os.Getenv(resourceProfileDir)
			serverCmd := exec.Command(os.Args[0], "-test.run=^TestResourceProfileHelper$")
			serverCmd.Env = append(os.Environ(), resourceProfileRole+"=server", resourceProfileScene+"="+scenario, resourceProfileDir+"="+dir)
			stdout, err := serverCmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			serverCmd.Stderr = os.Stderr
			if err = serverCmd.Start(); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(stdout)
			line, err := reader.ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "READY ") {
				t.Fatalf("server ready line %q: %v", line, err)
			}
			addr := strings.TrimSpace(strings.TrimPrefix(line, "READY "))
			profileNames := []string{scenario + "-server"}
			var sinkCmd *exec.Cmd
			if scenario == "flood" {
				sinkIP := "198.18.0.99"
				profileNames = append(profileNames, scenario+"-sink-"+sinkIP)
				sinkCmd = exec.Command(os.Args[0], "-test.run=^TestResourceProfileHelper$")
				sinkCmd.Env = append(os.Environ(),
					resourceProfileRole+"=sink", resourceProfileScene+"="+scenario,
					resourceProfileDir+"="+dir, resourceProfileAddr+"="+addr,
					resourceProfileIP+"="+sinkIP, resourceProfileName+"=sink-"+sinkIP,
				)
				sinkCmd.Stderr = os.Stderr
				sinkStdout, pipeErr := sinkCmd.StdoutPipe()
				if pipeErr != nil {
					t.Fatal(pipeErr)
				}
				if err = sinkCmd.Start(); err != nil {
					t.Fatal(err)
				}
				ready, readErr := bufio.NewReader(sinkStdout).ReadString('\n')
				if readErr != nil || !strings.Contains(ready, "SINK READY") {
					t.Fatalf("sink ready line %q: %v", ready, readErr)
				}
			}
			clientCount := 1
			clients := make([]*exec.Cmd, 0, clientCount)
			for i := 0; i < clientCount; i++ {
				ip := fmt.Sprintf("198.18.0.%d", i+2)
				profileNames = append(profileNames, scenario+"-client-"+ip)
				cmd := exec.Command(os.Args[0], "-test.run=^TestResourceProfileHelper$")
				cmd.Env = append(os.Environ(),
					resourceProfileRole+"=client", resourceProfileScene+"="+scenario,
					resourceProfileDir+"="+dir, resourceProfileAddr+"="+addr,
					resourceProfileIP+"="+ip, resourceProfileName+"=client-"+ip,
				)
				cmd.Stdout = os.Stdout
				cmd.Stderr = os.Stderr
				if err = cmd.Start(); err != nil {
					t.Fatal(err)
				}
				clients = append(clients, cmd)
			}
			for _, cmd := range clients {
				if err = cmd.Wait(); err != nil {
					t.Fatal(err)
				}
			}
			if sinkCmd != nil {
				if err = sinkCmd.Wait(); err != nil {
					t.Fatal(err)
				}
			}
			remaining, readErr := io.ReadAll(reader)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if err = serverCmd.Wait(); err != nil {
				t.Fatal(err)
			}
			t.Logf("server resource output:\n%s", remaining)
			if scenario == "flood" {
				text := string(remaining)
				if !strings.Contains(text, "resource_budget_drops") || strings.Contains(text, "resource_budget_drops client=0 global=0") {
					t.Fatalf("flood did not exercise budget shedding: %s", text)
				}
			}
			for _, name := range profileNames {
				for _, suffix := range []string{".cpu.pprof", ".heap.pprof", ".goroutine.txt", ".meta.txt"} {
					info, statErr := os.Stat(filepath.Join(dir, name+suffix))
					if statErr != nil || info.Size() == 0 {
						t.Fatalf("profile %s: info=%v err=%v", name+suffix, info, statErr)
					}
				}
			}
		})
	}
}
