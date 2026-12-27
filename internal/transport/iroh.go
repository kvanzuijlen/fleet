package transport

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
)

var irohTicketRe = regexp.MustCompile(`\bnode[a-z2-7]{20,}\b`)

// Iroh implements pure-P2P QUIC connectivity with NAT hole-punching using Iroh (`dumbpipe`).
// It establishes a pooled local loopback tunnel per Iroh node ticket and runs the full
// authenticated fleet HTTP RPC protocol (including streaming exec and port forwarding) over it.
type Iroh struct {
	httpDelegate

	DumbpipeBinary string
	lan            *LAN

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu      sync.Mutex
	closed  bool
	tunnels map[string]*irohTunnel
	dialing map[string]chan struct{}
}

type irohTunnel struct {
	localAddr string
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	done      chan struct{}
}

func (t *irohTunnel) alive() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

// NewIroh creates a pure-P2P Iroh transport.
func NewIroh() *Iroh {
	lan := NewLAN()
	lan.name = "iroh"
	baseCtx, baseCancel := context.WithCancel(context.Background())
	ir := &Iroh{
		DumbpipeBinary: "dumbpipe",
		lan:            lan,
		baseCtx:        baseCtx,
		baseCancel:     baseCancel,
		tunnels:        make(map[string]*irohTunnel),
		dialing:        make(map[string]chan struct{}),
	}
	ir.httpDelegate = httpDelegate{
		resolve: func(ctx context.Context, node fleet.Node) (*LAN, fleet.Node, error) {
			rn, err := ir.routedNode(ctx, node)
			if err != nil {
				return nil, fleet.Node{}, err
			}
			return ir.lan, rn, nil
		},
	}
	return ir
}

func (i *Iroh) Name() string { return "iroh" }

func (i *Iroh) bin() string {
	if i.DumbpipeBinary != "" {
		return i.DumbpipeBinary
	}
	return "dumbpipe"
}

// Close shuts down all active P2P tunnels and prevents new ones from starting.
func (i *Iroh) Close() error {
	i.mu.Lock()
	i.closed = true
	i.baseCancel()
	tunnels := make([]*irohTunnel, 0, len(i.tunnels))
	for k, t := range i.tunnels {
		tunnels = append(tunnels, t)
		delete(i.tunnels, k)
	}
	i.mu.Unlock()

	for _, t := range tunnels {
		t.cancel()
		<-t.done
	}
	return nil
}

// TunnelEndpoint resolves an Iroh ticket to its local loopback HTTP endpoint for TCP port forwarding.
func (i *Iroh) TunnelEndpoint(ctx context.Context, node fleet.Node) (fleet.Node, func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	rn, err := i.routedNode(ctx, node)
	if err != nil {
		return fleet.Node{}, nil, err
	}
	return rn, nil, nil
}

func (i *Iroh) routedNode(ctx context.Context, node fleet.Node) (fleet.Node, error) {
	ticket := strings.TrimSpace(node.Address)
	if ticket == "" {
		return fleet.Node{}, fmt.Errorf("iroh node %q has empty ticket address", node.Name)
	}
	if strings.HasPrefix(ticket, "http://") || strings.HasPrefix(ticket, "https://") {
		return node, nil
	}

	localAddr, err := i.ensureTunnel(ctx, ticket)
	if err != nil {
		return fleet.Node{}, err
	}
	cloned := node
	cloned.Address = "http://" + localAddr
	return cloned, nil
}

func (i *Iroh) ensureTunnel(ctx context.Context, ticket string) (string, error) {
	for {
		i.mu.Lock()
		if i.closed {
			i.mu.Unlock()
			return "", fmt.Errorf("iroh transport is closed")
		}
		if existing, ok := i.tunnels[ticket]; ok {
			if existing.alive() {
				addr := existing.localAddr
				i.mu.Unlock()
				return addr, nil
			}
			existing.cancel()
			delete(i.tunnels, ticket)
		}
		if waitCh, inFlight := i.dialing[ticket]; inFlight {
			i.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		waitCh := make(chan struct{})
		i.dialing[ticket] = waitCh
		i.mu.Unlock()

		addr, err := i.startTunnel(ctx, ticket)

		i.mu.Lock()
		delete(i.dialing, ticket)
		close(waitCh)
		i.mu.Unlock()

		return addr, err
	}
}

func (i *Iroh) startTunnel(ctx context.Context, ticket string) (string, error) {
	binPath, err := exec.LookPath(i.bin())
	if err != nil {
		return "", fmt.Errorf("iroh P2P transport requires `dumbpipe` on PATH (install: `cargo install dumbpipe` or `curl -sL https://www.dumbpipe.dev/install.sh | sh`): %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("allocate local iroh tunnel port: %w", err)
	}
	localAddr := ln.Addr().String()
	_ = ln.Close()

	tctx, cancel := context.WithCancel(i.baseCtx)
	cmd := exec.CommandContext(tctx, binPath, "connect-tcp", "--addr", localAddr, ticket)
	if err := cmd.Start(); err != nil {
		cancel()
		return "", fmt.Errorf("start dumbpipe connect-tcp: %w", err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	ready := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			cancel()
			return "", fmt.Errorf("dumbpipe connect-tcp exited before listening on %s", localAddr)
		default:
		}
		conn, err := net.DialTimeout("tcp", localAddr, 150*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			ready = true
			break
		}
		select {
		case <-done:
			cancel()
			return "", fmt.Errorf("dumbpipe connect-tcp exited before listening on %s", localAddr)
		case <-ctx.Done():
			cancel()
			<-done
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !ready {
		cancel()
		<-done
		return "", fmt.Errorf("iroh tunnel did not become ready on %s within 5s", localAddr)
	}

	tun := &irohTunnel{localAddr: localAddr, cmd: cmd, cancel: cancel, done: done}
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		cancel()
		<-done
		return "", fmt.Errorf("iroh transport closed while starting tunnel")
	}
	if prev, ok := i.tunnels[ticket]; ok {
		prev.cancel()
	}
	i.tunnels[ticket] = tun
	i.mu.Unlock()
	return localAddr, nil
}

// StartIrohListener exposes a local TCP HTTP daemon address (e.g. "127.0.0.1:7420")
// over Iroh P2P QUIC using `dumbpipe listen-tcp`, returning the discovered node ticket and a stop func.
func StartIrohListener(ctx context.Context, dumbpipeBin, targetHostPort string) (ticket string, stop func(), err error) {
	if dumbpipeBin == "" {
		dumbpipeBin = "dumbpipe"
	}
	binPath, err := exec.LookPath(dumbpipeBin)
	if err != nil {
		return "", nil, fmt.Errorf("`dumbpipe` not found on PATH (install: `cargo install dumbpipe` or `curl -sL https://www.dumbpipe.dev/install.sh | sh`): %w", err)
	}

	lctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(lctx, binPath, "listen-tcp", "--host", targetHostPort)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return "", nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return "", nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, fmt.Errorf("start dumbpipe listen-tcp: %w", err)
	}

	ticketCh := make(chan string, 1)
	errCapture := newCappedBuffer(8192)
	scanAndDrain := func(r io.Reader, captureErr bool) {
		br := bufio.NewReader(r)
		for {
			line, readErr := br.ReadString('\n')
			if line != "" {
				if captureErr {
					_, _ = errCapture.WriteString(line)
				}
				if m := ExtractIrohTicket(line); m != "" {
					select {
					case ticketCh <- m:
					default:
					}
					_, _ = io.Copy(io.Discard, br)
					return
				}
			}
			if readErr != nil {
				return
			}
		}
	}
	go scanAndDrain(stdout, false)
	go scanAndDrain(stderr, true)

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	stopFn := func() {
		cancel()
		err := <-waitCh
		_ = err
	}

	select {
	case t := <-ticketCh:
		return t, stopFn, nil
	case waitErr := <-waitCh:
		cancel()
		msg := strings.TrimSpace(errCapture.String())
		if msg != "" {
			return "", nil, fmt.Errorf("dumbpipe listen-tcp exited early (%w): %s", waitErr, msg)
		}
		return "", nil, fmt.Errorf("dumbpipe listen-tcp exited before emitting ticket: %w", waitErr)
	case <-time.After(10 * time.Second):
		stopFn()
		return "", nil, fmt.Errorf("timed out waiting for iroh ticket from dumbpipe listen-tcp")
	case <-ctx.Done():
		stopFn()
		return "", nil, ctx.Err()
	}
}

// ExtractIrohTicket extracts an Iroh `node...` base32 ticket from dumbpipe output.
func ExtractIrohTicket(line string) string {
	return irohTicketRe.FindString(line)
}
