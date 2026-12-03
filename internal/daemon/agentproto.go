package daemon

// THE easyvm-agent PROTOCOL, AS A HOST-SIDE CLIENT - OVER A REVERSE CONNECTION.
//
// = THE DIRECTION, BECAUSE THE PIPELINE IS NAT-ONLY ======================================
//
// The daemon does NOT dial the guest. Under NAT nothing can open a connection INTO the guest without
// a per-port DNAT, and the two old shapes both fought that: the HTTP agent dialled `172.30.0.2:47590`
// (inbound, which real NAT blocks), and the virtio-serial agent needed a qemu chardev (no NAT, but
// also no driver on macOS/illumos and slow on serial). So the guest's easyvm-agent DIALS OUT to the
// daemon at boot - an ordinary outbound connection NAT forwards - and the daemon accepts it on its
// bridge listener (see reverse.go). This file is the client half that speaks over THAT accepted
// connection.
//
// = THE PROTOCOL, AND WHY IT IS NOT QGA's ===============================================
//
//	{"id":7,"op":"exec","auth":"…","body":{"shell":"ver"}}
//	{"id":7,"ok":true,"body":{"job":"j1"}}
//	{"id":8,"op":"job","body":{"job":"j1","wait":true}}
//	{"id":8,"ok":true,"body":{"state":"exited","code":0,"stdout":"…"}}
//
// FRAMES ARE LENGTH-PREFIXED: uint32 big-endian, then that many bytes of JSON. A body may contain a
// newline without the framing caring, which newline-delimited JSON cannot do.
//
// `exec` THEN `job` IS ONE ROUND TRIP EACH, AND THE SECOND ONE BLOCKS ON THE GUEST until the command
// finishes. QGA instead returns a pid and makes the HOST poll, which spends the host's timeout budget
// re-asking a question the guest already knows the answer to.
//
// THE CONNECTION ARRIVES ONCE AND IS KEPT (reverse.go owns it). A caller does NOT dial: it takes the
// current *agentConn from the machine's reverseAgent and sends frames on it. A guest whose agent
// restarts opens a new connection, which replaces the old one, so a caller that finds the connection
// broken re-fetches it rather than holding a dead socket.

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

// agentProtoVersion is the protocol version this daemon speaks. The guest announces its own in
// `info`; a mismatch is reported rather than guessed at.
const agentProtoVersion = 1

// agentMaxFrame mirrors the guest's limit; a reply bigger than this is refused on both sides.
const agentMaxFrame = 64 << 20

// agentConn is one connection to the guest's agent - an ACCEPTED reverse connection (reverse.go) or,
// in tests, a pipe standing in for one.
type agentConn struct {
	conn net.Conn
	in   *bufio.Reader
	id   int64
	auth string
}

// agentError is the guest's refusal, carried as a value so a caller can branch on Code.
type agentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *agentError) Error() string {
	return fmt.Sprintf("the guest agent refused: %s: %s", e.Code, e.Message)
}

type agentReply struct {
	ID    int64           `json:"id"`
	OK    bool            `json:"ok"`
	Body  json.RawMessage `json:"body"`
	Error *agentError     `json:"error"`
}

// agentConnFromSlot returns the machine's live reverse-agent connection, waiting up to `timeout` for
// the guest to (re)connect. It is the reverse channel's replacement for `agentDial`: the daemon does
// not dial, it takes the connection the guest opened (reverse.go).
//
// A CALLER MAY HAVE TO WAIT, AND SHOULD: the guest's agent connects at boot, so a request that
// arrives a moment early is "not up yet", not a failure. `waitConn` polls for exactly that reason.
func agentConnFromSlot(slot *machineSlot, timeout time.Duration) (*agentConn, error) {
	if slot == nil || slot.reverse == nil {
		return nil, fmt.Errorf("this machine has no reverse agent listener; it was launched " +
			"without the agent channel")
	}
	return slot.reverse.waitConn(timeout)
}

func (c *agentConn) Close() error { return c.conn.Close() }

// call sends one request and reads the one reply with the same id.
func (c *agentConn) call(op string, body any, timeout time.Duration) (json.RawMessage, error) {
	c.id++
	id := c.id
	var raw json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	req := map[string]any{"id": id, "op": op}
	if c.auth != "" {
		req["auth"] = c.auth
	}
	if raw != nil {
		req["body"] = raw
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := c.writeFrame(payload); err != nil {
		return nil, fmt.Errorf("sending %s: %w", op, err)
	}
	_ = c.conn.SetDeadline(time.Now().Add(timeout))

	reply, err := c.readFrame()
	if err != nil {
		return nil, fmt.Errorf("reading the agent's answer to %s: %w", op, err)
	}
	if reply.ID != id {
		return nil, fmt.Errorf("the agent answered id %d to a request with id %d; replies are "+
			"correlated by id and this one is not ours", reply.ID, id)
	}
	if reply.Error != nil {
		return nil, reply.Error
	}
	if !reply.OK {
		return nil, fmt.Errorf("the agent answered %s with ok=false and no error", op)
	}
	return reply.Body, nil
}

func (c *agentConn) writeFrame(payload []byte) error {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := c.conn.Write(hdr[:]); err != nil {
		return err
	}
	_, err := c.conn.Write(payload)
	return err
}

func (c *agentConn) readFrame() (*agentReply, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(c.in, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 {
		return nil, fmt.Errorf("the agent sent a zero-length frame")
	}
	if n > agentMaxFrame {
		return nil, fmt.Errorf("the agent sent a %d-byte frame, over the %d-byte limit", n, agentMaxFrame)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.in, buf); err != nil {
		return nil, err
	}
	var reply agentReply
	if err := json.Unmarshal(buf, &reply); err != nil {
		return nil, fmt.Errorf("the agent's frame is not JSON: %w", err)
	}
	return &reply, nil
}

// agentInfo is what `info` answers: the guest's name, version, protocol and the ops it runs.
type agentInfo struct {
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Protocol   int      `json:"protocol"`
	OS         string   `json:"os"`
	Privileged bool     `json:"privileged"`
	Ops        []string `json:"ops"`
}

func agentInfoOf(c *agentConn) (agentInfo, error) {
	var out agentInfo
	raw, err := c.call("info", nil, 15*time.Second)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("`info` is not the shape this daemon knows: %w", err)
	}
	if out.Protocol != agentProtoVersion {
		return out, fmt.Errorf("the guest speaks protocol v%d and this daemon speaks v%d; a guest "+
			"and a host that disagree about the wire are not worth guessing at",
			out.Protocol, agentProtoVersion)
	}
	return out, nil
}

// agentExec runs one command and waits for it, on the guest's clock.
//
// IT IS `exec` + `job{"wait":true}`, NOT A POLL LOOP. The wait is a blocking read on the socket, so an
// idle host costs one connection and no wakeups, and the command's own duration is bounded by the
// caller's timeout rather than by a poll interval.
func agentExec(r *reverseAgent, shell string, argv []string, timeout time.Duration) (int, string, error) {
	c, err := r.waitConn(timeout)
	if err != nil {
		return 0, "", err
	}
	// DO NOT CLOSE THE CONNECTION: the reverse channel is OURS and long-lived. Closing it here would
	// tear down the machine's only agent channel after one command. The guest replaces it only when
	// its own agent restarts.

	body := map[string]any{}
	if len(argv) > 0 {
		body["argv"] = argv
	} else {
		body["shell"] = shell
	}
	raw, err := c.call("exec", body, timeout)
	if err != nil {
		return 0, "", err
	}
	var started struct {
		Job string `json:"job"`
	}
	if err := json.Unmarshal(raw, &started); err != nil || started.Job == "" {
		return 0, "", fmt.Errorf("`exec` did not return a job name: %s", string(raw))
	}

	raw, err = c.call("job", map[string]any{"job": started.Job, "wait": true}, timeout)
	if err != nil {
		return 0, "", err
	}
	var done struct {
		State  string `json:"state"`
		Code   int    `json:"code"`
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
	}
	if err := json.Unmarshal(raw, &done); err != nil {
		return 0, "", fmt.Errorf("`job` is not the shape this daemon knows: %w", err)
	}
	if done.State != "exited" {
		return 0, done.Stdout + done.Stderr,
			fmt.Errorf("the job reported state %q after a `wait`: the agent is claiming to be "+
				"done and not reporting an exit", done.State)
	}
	return done.Code, done.Stdout + done.Stderr, nil
}

// agentPing reports whether the guest's reverse channel has a live agent. The connection is already
// pinged when accepted (reverse.go checks it before adopting), so the presence of a connection IS
// the answer.
func agentPing(r *reverseAgent) error {
	if r == nil {
		return fmt.Errorf("this machine has no reverse agent listener")
	}
	if c := r.conn(); c != nil {
		return nil
	}
	return fmt.Errorf("the guest agent has not connected yet")
}

// agentInfoString is `info` as one JSON line, so `/api/command {"command":"qga","text":"info"}`
// answers with the same shape whichever agent replied.
func agentInfoString(r *reverseAgent) (string, error) {
	c, err := r.waitConn(20 * time.Second)
	if err != nil {
		return "", err
	}
	info, err := agentInfoOf(c)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}
