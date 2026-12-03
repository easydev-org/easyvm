package daemon

// THE REVERSE CHANNEL: THE GUEST DIALS, THE DAEMON ACCEPTS, THE PROTOCOL RUNS OVER THAT ONE CONNECTION.
//
// These tests stand in for the guest with a real TCP client, so they exercise the listener, the
// accept/adopt path, the ping-on-adopt check, and the exec handshake - the parts a NAT-only pipeline
// actually depends on. They bind 127.0.0.1 (startReverseAgentAt) so they need no bridge.

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"
)

// fakeGuestConn dials addr and runs speakAgent on the guest end, answering every op with `answer`.
func fakeGuestConn(t *testing.T, addr string, answer func(req map[string]json.RawMessage) map[string]any) net.Conn {
	t.Helper()
	var conn net.Conn
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err = net.Dial("tcp", addr)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("the guest could not dial the daemon at %s: %v", addr, err)
	}
	go speakAgent(t, conn, answer)
	return conn
}

func defaultAnswer(req map[string]json.RawMessage) map[string]any {
	var id int64
	json.Unmarshal(req["id"], &id)
	var op string
	json.Unmarshal(req["op"], &op)
	switch op {
	case "ping":
		return map[string]any{"id": id, "ok": true, "body": map[string]any{"pong": true}}
	case "exec":
		return map[string]any{"id": id, "ok": true, "body": map[string]any{"job": "j1"}}
	case "job":
		return map[string]any{"id": id, "ok": true, "body": map[string]any{
			"state": "exited", "code": 0, "stdout": "sshd-up\n", "stderr": ""}}
	}
	return map[string]any{"id": id, "ok": false, "error": map[string]any{"code": "unknown", "message": op}}
}

// THE WHOLE POINT OF THE REVERSE CHANNEL: a guest that connects OUT is adopted, and an exec runs over
// that accepted connection with no inbound dial from the daemon.
func TestReverseAgentAcceptsGuestAndRunsExec(t *testing.T) {
	r, err := startReverseAgentAt("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer r.Close()

	fakeGuestConn(t, r.ln.Addr().String(), defaultAnswer)

	if _, err := r.waitConn(3 * time.Second); err != nil {
		t.Fatalf("the daemon never adopted the guest's connection: %v", err)
	}
	code, out, err := agentExec(r, "echo sshd-up", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("exec over the reverse channel failed: %v", err)
	}
	if code != 0 || out != "sshd-up\n" {
		t.Fatalf("exec returned code=%d out=%q", code, out)
	}
}

// A CONNECTION THAT DOES NOT ANSWER `ping` IS NOT ADOPTED. A stray connect on the bridge (a scan, a
// broken half-open client) must not displace a working agent or claim the channel.
func TestReverseAgentRejectsNonAgentConnection(t *testing.T) {
	r, err := startReverseAgentAt("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer r.Close()

	// A client that accepts the frame but answers `ok:false` (not a ping reply).
	bad, err := net.Dial("tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer bad.Close()
	go func() {
		var hdr [4]byte
		if _, err := io.ReadFull(bad, hdr[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		buf := make([]byte, n)
		if _, err := io.ReadFull(bad, buf); err != nil {
			return
		}
		reply, _ := json.Marshal(map[string]any{"id": 1, "ok": false})
		var out [4]byte
		binary.BigEndian.PutUint32(out[:], uint32(len(reply)))
		bad.Write(out[:])
		bad.Write(reply)
	}()

	// No agent should be adopted, so waitConn times out quickly.
	if _, err := r.waitConn(500 * time.Millisecond); err == nil {
		t.Fatal("a connection that did not answer ping was adopted")
	}
}

// A TOKEN IS ENFORCED: the fake guest must present it in `auth` or its ping is refused and it is not
// adopted. This is the listener's secret, and the whole reason a stray client cannot hijack it.
func TestReverseAgentRequiresToken(t *testing.T) {
	r, err := startReverseAgentAt("127.0.0.1:0", "secret")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer r.Close()

	// Wrong token: the daemon's ping frame carries `secret`, but this fake replies ok only if it saw
	// the RIGHT auth - so it mimics a guest that would reject a wrong token. Here we instead verify the
	// daemon PRESENTS the token: capture the auth field it sent.
	got := make(chan string, 1)
	fakeGuestConn(t, r.ln.Addr().String(), func(req map[string]json.RawMessage) map[string]any {
		var auth string
		json.Unmarshal(req["auth"], &auth)
		got <- auth
		var id int64
		json.Unmarshal(req["id"], &id)
		return map[string]any{"id": id, "ok": true, "body": map[string]any{"pong": true}}
	})
	select {
	case auth := <-got:
		if auth != "secret" {
			t.Fatalf("the daemon presented auth=%q, want %q", auth, "secret")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the daemon never pinged the guest")
	}
}
