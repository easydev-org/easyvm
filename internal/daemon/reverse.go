package daemon

// THE REVERSE AGENT CHANNEL: THE GUEST DIALS OUT, THE DAEMON LISTENS.
//
// = WHY REVERSE, AND WHY THIS REPLACES THE OLD SHAPE ====================================
//
// The pipeline is NAT-ONLY. Under NAT a guest reaches the outside by opening a connection; nothing
// outside can open one back IN to the guest without an explicit DNAT per port. The old agent shapes
// both fought that: the HTTP agent dialled `172.30.0.2:47590` (an INBOUND connection, which NAT
// blocks - it only ever worked because the tap is a plain bridge inside the container, i.e. NOT a
// real NAT), and the virtio-serial agent hung off a qemu chardev (no NAT at all, but also no
// cross-OS driver for macOS/illumos and slow on serial).
//
// SO THE DIRECTION IS FLIPPED TO WHAT NAT ALLOWS. The daemon LISTENS on the bridge address
// (`172.30.0.1:<port>`, which the guest already routes to: it is the same address the guest fetches
// its bootstrap/DNS from); the guest's easyvm-agent opens ONE outbound TCP connection to it at boot.
// From the guest's side that is an ordinary outbound connection (SNAT'd like any other), so no NAT
// rule, no DNAT and no hostfwd is needed. From the daemon's side it is one accepted connection it
// keeps and speaks the length-prefixed protocol on.
//
// = WHY THE BOUNDARY IS THE LISTENER, NOT THE CONNECTION ===============================
//
// The listener binds the BRIDGE address, so only something on the bridge (this guest, or a process
// in the daemon's own netns) can connect - not the wider network. And the guest's agent never LISTENS
// itself, so no process inside the guest can reach it either: the guest only ever made an outbound
// call. That is a smaller surface than "anyone who can route to 172.30.0.2:47590", which was the
// reason the HTTP transport was rejected.

import (
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/easydev-org/easyvm/internal/daemon/agentpb"
	easyvmnet "github.com/easydev-org/easyvm/internal/net"
)

// agentReversePort is where the daemon listens for the guest's outbound agent connection. It is the
// same number the agent has always used (easyvm-agent's default), just now on the LISTEN side of a
// reverse connection rather than the dial side of an inbound one.
const agentReversePort = 47590

// reverseAgent owns the listener and the one accepted guest connection for one machine.
//
// IT HOLDS THE CONNECTION, NOT JUST THE LISTENER, because a reverse channel is established BY THE
// GUEST and there is exactly one of it per machine. A second accepted connection replaces the first
// (a guest that restarted its agent) so a wedged old socket cannot shadow a live new one.
type reverseAgent struct {
	ln net.Listener
	mu sync.Mutex
	c  *agentConn
	// token is the shared secret the guest must present in every frame's `auth`; empty disables the
	// check, exactly like the forward transport's token.
	token string
}

// startReverseAgent binds the bridge address and begins accepting the guest's connection.
//
// IT DOES NOT WAIT FOR THE GUEST. The listener exists the moment this returns; the guest dials in
// when its agent starts, which is after boot - so the caller waits for the CONNECTION with
// `waitConn`, the same way the old code waited for a pid. Binding before boot is deliberate: a
// listener that appears after the guest has already tried to connect would miss the first attempt
// and need a retry inside the guest.
func startReverseAgent(token string) (*reverseAgent, error) {
	return startReverseAgentAt(net.JoinHostPort(easyvmnet.BridgeIP, strconv.Itoa(agentReversePort)), token)
}

// startReverseAgentAt binds an explicit address. Production uses the bridge address; tests use
// 127.0.0.1 so they run without a bridge.
func startReverseAgentAt(addr, token string) (*reverseAgent, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listening for the guest agent on %s: %w (the bridge must exist "+
			"before the machine starts; easyvmnet.Up brings it up)", addr, err)
	}
	r := &reverseAgent{ln: ln, token: token}
	go r.acceptLoop()
	return r, nil
}

// acceptLoop takes connections until the listener closes. Each accepted connection is pinged and, if
// it answers, becomes the current agent; a connection that does not answer `ping` is closed and
// ignored, so a stray connect (a port scan on the bridge) cannot displace a working agent.
func (r *reverseAgent) acceptLoop() {
	for {
		conn, err := r.ln.Accept()
		if err != nil {
			return // the listener was closed: the machine is gone
		}
		go r.adopt(conn)
	}
}

func (r *reverseAgent) adopt(conn net.Conn) {
	c := newAgentConn(conn, r.token)
	// PING ON ADOPT: a connection that does not answer `ping` is not the agent (a stray connect on the
	// bridge, a half-open client). Only a real agent displaces the current one.
	if _, err := c.roundTrip(&agentpb.Request{Op: &agentpb.Request_Ping{Ping: &agentpb.PingRequest{}}},
		15*time.Second); err != nil {
		_ = conn.Close()
		return
	}
	r.mu.Lock()
	old := r.c
	r.c = c
	r.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// waitConn blocks until a guest agent has connected, or the budget expires. It is the reverse
// channel's equivalent of "wait for the agent to answer" - the answer IS the connection.
func (r *reverseAgent) waitConn(timeout time.Duration) (*agentConn, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		c := r.c
		r.mu.Unlock()
		if c != nil {
			return c, nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return nil, fmt.Errorf("the guest agent never connected to %s within %s "+
		"(the agent must start at boot and dial the bridge address)", r.ln.Addr(), timeout)
}

// conn returns the current connection without waiting, or nil.
func (r *reverseAgent) conn() *agentConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.c
}

// Close stops accepting and drops any live connection.
func (r *reverseAgent) Close() {
	if r.ln != nil {
		_ = r.ln.Close()
	}
	r.mu.Lock()
	c := r.c
	r.c = nil
	r.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}
