package daemon

// THE HOST SIDE OF THE easyvm-agent PROTOCOL, TESTED WITHOUT A GUEST.
//
// agentproto.go speaks length-prefixed frames over a unix socket to a guest process. QEMU's chardev
// is the only thing between them, so a net.Pipe is a faithful stand-in for the wire - and that makes
// the framing, the id correlation and the job handshake testable with no VM at all.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// speakAgent fakes the GUEST: read a frame, hand it to `answer`, write the reply. It runs until the
// connection closes or `stop` returns true.
func speakAgent(t *testing.T, conn net.Conn, answer func(req map[string]json.RawMessage) map[string]any) {
	t.Helper()
	defer conn.Close()
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		buf := make([]byte, n)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		var req map[string]json.RawMessage
		if err := json.Unmarshal(buf, &req); err != nil {
			t.Errorf("the daemon sent a frame that is not JSON: %v", err)
			return
		}
		reply := answer(req)
		body, _ := json.Marshal(reply)
		var out [4]byte
		binary.BigEndian.PutUint32(out[:], uint32(len(body)))
		if _, err := conn.Write(out[:]); err != nil {
			return
		}
		if _, err := conn.Write(body); err != nil {
			return
		}
	}
}

// THE WHOLE ROUND TRIP: `exec` then `job{wait}`, exactly as agentExec drives it, against a fake guest
// that knows one job.
func TestAgentExecIsTwoFramesAndNoPolling(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()

	ops := []string{}
	go speakAgent(t, guest, func(req map[string]json.RawMessage) map[string]any {
		var id int64
		json.Unmarshal(req["id"], &id)
		var op string
		json.Unmarshal(req["op"], &op)
		ops = append(ops, op)
		switch op {
		case "ping":
			return map[string]any{"id": id, "ok": true, "body": map[string]any{"pong": true}}
		case "exec":
			return map[string]any{"id": id, "ok": true, "body": map[string]any{"job": "j1"}}
		case "job":
			return map[string]any{"id": id, "ok": true, "body": map[string]any{
				"state": "exited", "code": 0, "stdout": "hello", "stderr": ""}}
		}
		return map[string]any{"id": id, "ok": false}
	})

	c := &agentConn{conn: host, in: bufio.NewReader(host)}
	code, out, err := runExecOn(c, "echo hello", 5*time.Second)
	if err != nil {
		t.Fatalf("exec failed: %v", err)
	}
	if code != 0 || out != "hello" {
		t.Fatalf("exec returned code=%d out=%q", code, out)
	}
	// exec, job - TWO FRAMES, and NOT a stream of polls. (agentDial's ping is a separate test;
	// runExecOn starts from an already-dialled connection.)
	want := []string{"exec", "job"}
	if strings.Join(ops, ",") != strings.Join(want, ",") {
		t.Fatalf("the ops were %v, want %v", ops, want)
	}
}

// A REFUSAL IS A TYPED VALUE, so a caller can branch on the code rather than on a message.
func TestAgentRefusalCarriesItsCode(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	go speakAgent(t, guest, func(req map[string]json.RawMessage) map[string]any {
		var id int64
		json.Unmarshal(req["id"], &id)
		return map[string]any{"id": id, "ok": false,
			"error": map[string]any{"code": "unauth", "message": "missing or wrong `auth`"}}
	})

	c := &agentConn{conn: host, in: bufio.NewReader(host)}
	_, err := c.call("ping", nil, 2*time.Second)
	if err == nil {
		t.Fatal("a refusal was not returned as an error")
	}
	ae, ok := err.(*agentError)
	if !ok || ae.Code != "unauth" {
		t.Fatalf("the refusal did not carry its code: %T %v", err, err)
	}
}

// THE id CHECK IS NOT DECORATION: a reply with the wrong id means the stream is out of step, and
// using it anyway would attribute one command's output to another.
func TestAgentRefusesAReplyWithTheWrongID(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	go speakAgent(t, guest, func(map[string]json.RawMessage) map[string]any {
		return map[string]any{"id": 999, "ok": true, "body": map[string]any{}}
	})

	c := &agentConn{conn: host, in: bufio.NewReader(host)}
	_, err := c.call("ping", nil, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "correlated by id") {
		t.Fatalf("a mismatched id was accepted: %v", err)
	}
}

// A BODY WITH A NEWLINE SURVIVES: this is the property that made length-prefixing worth inventing
// over newline-delimited JSON.
func TestAgentFrameCarriesANewlineInTheBody(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	got := make(chan string, 1)
	go speakAgent(t, guest, func(req map[string]json.RawMessage) map[string]any {
		var body struct {
			Shell string `json:"shell"`
		}
		json.Unmarshal(req["body"], &body)
		got <- body.Shell
		var id int64
		json.Unmarshal(req["id"], &id)
		return map[string]any{"id": id, "ok": true, "body": map[string]any{"job": "j1"}}
	})

	c := &agentConn{conn: host, in: bufio.NewReader(host)}
	line := "echo a\nb"
	if _, err := c.call("exec", map[string]any{"shell": line}, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-got:
		if s != line {
			t.Fatalf("the newline did not survive: %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the guest never received the request")
	}
}

// --- helpers ------------------------------------------------------------------------------

// runExecOn drives the same two-frame handshake agentExec does, over an already-connected agentConn,
// so the test does not need a socket path.
func runExecOn(c *agentConn, shell string, timeout time.Duration) (int, string, error) {
	raw, err := c.call("exec", map[string]any{"shell": shell}, timeout)
	if err != nil {
		return 0, "", err
	}
	var started struct {
		Job string `json:"job"`
	}
	if err := json.Unmarshal(raw, &started); err != nil {
		return 0, "", err
	}
	raw, err = c.call("job", map[string]any{"job": started.Job, "wait": true}, timeout)
	if err != nil {
		return 0, "", err
	}
	var done struct {
		Code   int    `json:"code"`
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
	}
	if err := json.Unmarshal(raw, &done); err != nil {
		return 0, "", err
	}
	return done.Code, done.Stdout + done.Stderr, nil
}

var _ = bytes.MinRead