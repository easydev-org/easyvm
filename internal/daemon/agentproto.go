package daemon

// THE easyvm-agent PROTOCOL, AS A HOST-SIDE CLIENT.
//
// = WHY, IN ONE PARAGRAPH ===============================================================
//
// A Windows guest has no sshd and no qemu-guest-agent, so commands reach it through easyvm-agent.
// That agent used to be HTTP on the tap network (172.30.0.2:47590) - whose boundary is "whoever can
// route to that port": the whole 172.30.0.0/24 plus every process in the guest. Measuring that was
// enough to reject it. easyvm-agent now also speaks ITS OWN protocol over a VIRTIO-SERIAL PORT, whose
// guest side is a device object and whose host side is this daemon's unix socket - so nothing on a
// network can reach `exec`, and the boundary is a file permission, which is what qemu-guest-agent's
// boundary is too.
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
// THE SOCKET IS THE SAME ONE QEMU ALREADY SERVES for virtio-serial
//
//	-chardev socket,id=agent0,path=agent.sock,server=on,wait=off
//	-device virtio-serial
//	-device virtserialport,chardev=agent0,name=org.easyvm.agent.0
//
// so a leg that already attaches a virtio-serial port gets this for free, and both agents can coexist
// on one guest (`org.easyvm.agent.0` vs qemu-guest-agent's `org.qemu.guest_agent.0`).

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

// agentConn is one dialled connection to the guest's agent.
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

// agentDial connects to the virtio-serial socket and pings it.
//
// PING FIRST, FOR THE SAME REASON qgaDial does: qemu creates the unix socket whether or not anything
// in the guest ever opened its end, so a successful `connect` proves the HOST side exists and nothing
// about the guest.
func agentDial(sock, token string, timeout time.Duration) (*agentConn, error) {
	conn, err := net.DialTimeout("unix", sock, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connecting to the guest agent at %s: %w. The socket exists whether "+
			"or not an agent opened the guest side, so this says the GUEST has none running on "+
			"org.easyvm.agent.0", sock, err)
	}
	c := &agentConn{conn: conn, in: bufio.NewReader(conn), auth: token}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := c.call("ping", nil, 15*time.Second); err != nil {
		conn.Close()
		return nil, fmt.Errorf("the agent at %s does not answer `ping`: %w. The socket is open on "+
			"the host side, so this is the GUEST's agent: not installed, not running, or busy",
			sock, err)
	}
	return c, nil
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
func agentExec(sock, token string, shell string, argv []string, timeout time.Duration) (int, string, error) {
	c, err := agentDial(sock, token, timeout)
	if err != nil {
		return 0, "", err
	}
	defer c.Close()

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
// agentPing dials, pings and closes. A successful dial already pinged, so reaching here is the
// answer - the same shape as qgaPing.
func agentPing(sock, token string) error {
	c, err := agentDial(sock, token, 20*time.Second)
	if err != nil {
		return err
	}
	return c.Close()
}

// agentInfoString is `info` as one JSON line, so `/api/command {"command":"qga","text":"info"}`
// answers with the same shape whichever agent replied.
func agentInfoString(sock, token string) (string, error) {
	c, err := agentDial(sock, token, 20*time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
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
