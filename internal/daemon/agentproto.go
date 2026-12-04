package daemon

// THE easyvm-agent PROTOCOL v2, AS A HOST-SIDE CLIENT - protobuf over a REVERSE connection.
//
// = THE DIRECTION, BECAUSE THE PIPELINE IS NAT-ONLY ======================================
//
// The daemon does NOT dial the guest. Under NAT nothing opens INTO the guest without a per-port DNAT,
// so the guest's easyvm-agent DIALS OUT to the daemon at boot (reverse.go) and the daemon accepts
// that one connection. This file speaks the v2 wire over it.
//
// = THE WIRE ===========================================================================
//
//   varint length  then  that many bytes of a serialized agentpb.Frame
//
// A Frame is a oneof {Request, Reply, FileChunk}. Requests are typed (op is a oneof, no string
// dispatch), and a large file is many FileChunk frames (raw bytes, no base64) pulled one at a time so
// the guest holds one chunk in memory at any size.
//
// = CONCURRENCY ========================================================================
//
// The transport handles requests concurrently (the agent's servePort spawns a goroutine per frame and
// matches replies by Frame.id). So this client must ALSO be safe to call from several goroutines: one
// call serialises a whole request/reply under `mu`, because the wire is one stream and a half-written
// frame from two goroutines would corrupt it.

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/easydev-org/easyvm/internal/daemon/agentpb"
	"google.golang.org/protobuf/proto"
)

const agentProtoVersion = 2
const agentMaxFrame = 16 << 20

// agentConn is one connection to the guest's agent - an ACCEPTED reverse connection (reverse.go).
type agentConn struct {
	conn net.Conn

	mu   sync.Mutex // serialises request/reply: one frame at a time on the wire
	r    *bufio.Reader
	id   uint64
	auth string
}

func newAgentConn(conn net.Conn, auth string) *agentConn {
	return &agentConn{conn: conn, r: bufio.NewReader(conn), auth: auth}
}

func (c *agentConn) Close() error { return c.conn.Close() }

// writeFrame / readFrame: varint length + protobuf Frame.
func (c *agentConn) writeFrame(f *agentpb.Frame) error {
	body, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	if len(body) > agentMaxFrame {
		return fmt.Errorf("frame of %d bytes exceeds the %d-byte limit", len(body), agentMaxFrame)
	}
	var hdr [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(hdr[:], uint64(len(body)))
	if _, err := c.conn.Write(hdr[:n]); err != nil {
		return err
	}
	_, err = c.conn.Write(body)
	return err
}

func (c *agentConn) readFrame() (*agentpb.Frame, error) {
	n, err := binary.ReadUvarint(c.r)
	if err != nil {
		return nil, err
	}
	if n == 0 || n > agentMaxFrame {
		return nil, fmt.Errorf("bad frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.r, buf); err != nil {
		return nil, err
	}
	var f agentpb.Frame
	if err := proto.Unmarshal(buf, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// roundTrip sends one Request and returns its Reply. Serialised under mu.
func (c *agentConn) roundTrip(req *agentpb.Request, timeout time.Duration) (*agentpb.Reply, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.id++
	id := c.id
	req.Auth = c.auth
	if err := c.writeFrame(&agentpb.Frame{Id: id, Msg: &agentpb.Frame_Req{Req: req}}); err != nil {
		return nil, err
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		f, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		if f.GetId() != id {
			continue // a stray frame for another in-flight request; ids correlate, skip it
		}
		rep := f.GetReply()
		if rep == nil {
			return nil, fmt.Errorf("expected a Reply for id %d, got %T", id, f.GetMsg())
		}
		if !rep.GetOk() {
			return nil, &agentError{Code: rep.GetError().GetCode(), Message: rep.GetError().GetMessage()}
		}
		return rep, nil
	}
}

// agentError is the guest's refusal, carried as a value so a caller can branch on Code.
type agentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *agentError) Error() string {
	return fmt.Sprintf("the guest agent refused: %s: %s", e.Code, e.Message)
}

// agentInfo is what `info` answers.
type agentInfo struct {
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Protocol   int      `json:"protocol"`
	OS         string   `json:"os"`
	Arch       string   `json:"arch"`
	Privileged bool     `json:"privileged"`
	Ops        []string `json:"ops"`
}

func agentConnFromSlot(slot *machineSlot, timeout time.Duration) (*agentConn, error) {
	if slot == nil || slot.reverse == nil {
		return nil, fmt.Errorf("this machine has no reverse agent listener; it was launched " +
			"without the agent channel")
	}
	return slot.reverse.waitConn(timeout)
}

func agentInfoOf(c *agentConn) (agentInfo, error) {
	rep, err := c.roundTrip(&agentpb.Request{Op: &agentpb.Request_Info{Info: &agentpb.InfoRequest{}}},
		15*time.Second)
	if err != nil {
		return agentInfo{}, err
	}
	in := rep.GetInfo()
	if in == nil {
		return agentInfo{}, fmt.Errorf("`info` returned no info body")
	}
	if int(in.GetProtocol()) != agentProtoVersion {
		return agentInfo{}, fmt.Errorf("the guest speaks protocol v%d and this daemon speaks v%d",
			in.GetProtocol(), agentProtoVersion)
	}
	return agentInfo{
		Name: in.GetVersion(), Version: in.GetVersion(), Protocol: int(in.GetProtocol()),
		OS: in.GetOs(), Arch: in.GetArch(), Privileged: in.GetPrivileged(), Ops: in.GetOps(),
	}, nil
}

// agentExec runs one command and waits for it, on the guest's clock (exec -> job{wait}).
func agentExec(r *reverseAgent, shell string, argv []string, timeout time.Duration) (int, string, error) {
	c, err := r.waitConn(timeout)
	if err != nil {
		return 0, "", err
	}
	req := &agentpb.ExecRequest{}
	if len(argv) > 0 {
		req.Argv = argv
	} else {
		req.Shell = shell
	}
	rep, err := c.roundTrip(&agentpb.Request{Op: &agentpb.Request_Exec{Exec: req}}, timeout)
	if err != nil {
		return 0, "", err
	}
	pid := rep.GetExec().GetPid()
	if pid == 0 {
		return 0, "", fmt.Errorf("`exec` did not return a pid")
	}
	jrep, err := c.roundTrip(&agentpb.Request{Op: &agentpb.Request_Job{
		Job: &agentpb.JobRequest{Pid: pid, Wait: true}}}, timeout)
	if err != nil {
		return 0, "", err
	}
	j := jrep.GetJob()
	if j.GetState() != "exited" {
		return 0, string(j.GetStdout()) + string(j.GetStderr()),
			fmt.Errorf("the job reported state %q after a `wait`", j.GetState())
	}
	return int(j.GetCode()), string(j.GetStdout()) + string(j.GetStderr()), nil
}

// agentPing reports whether the guest's reverse channel has a live agent (the connection is pinged on
// adopt in reverse.go, so its presence is the answer).
func agentPing(r *reverseAgent) error {
	if r == nil {
		return fmt.Errorf("this machine has no reverse agent listener")
	}
	if c := r.conn(); c != nil {
		return nil
	}
	return fmt.Errorf("the guest agent has not connected yet")
}

// agentInfoString is `info` as one JSON line, for `/api/command {"command":"qga","text":"info"}`.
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

// agentShutdown asks the guest to power off via the agent's shutdown op. The op answers FIRST, then
// acts, so the reply arrives before the machine stops (a command run as a child would kill the agent
// before it could answer).
func agentShutdown(r *reverseAgent, mode agentpb.Mode2, timeout time.Duration) error {
	c, err := r.waitConn(timeout)
	if err != nil {
		return err
	}
	_, err = c.roundTrip(&agentpb.Request{Op: &agentpb.Request_Shutdown{
		Shutdown: &agentpb.ShutdownRequest{Mode: mode}}}, timeout)
	return err
}

// shutdownMode parses an optional {"mode":"halt|powerdown|reboot"} body; default powerdown.
func shutdownMode(body string) agentpb.Mode2 {
	switch {
	case strings.Contains(body, "reboot"):
		return agentpb.Mode2_REBOOT
	case strings.Contains(body, "halt"):
		return agentpb.Mode2_HALT
	default:
		return agentpb.Mode2_POWERDOWN
	}
}
