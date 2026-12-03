package daemon

// THE REVERSE CHANNEL (v2 protobuf): the guest dials, the daemon accepts, and a request/reply runs
// over that connection. The fake guest here speaks agentpb.Frame, so this pins the daemon's v2 client
// against a real TCP connection.

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/easydev-org/easyvm/internal/daemon/agentpb"
	"google.golang.org/protobuf/proto"
)

// fakeGuest runs a v2 agent on conn: read a Frame, answer it with `answer`, write the reply.
func fakeGuest(t *testing.T, conn net.Conn, answer func(req *agentpb.Request) *agentpb.Reply) {
	t.Helper()
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		n, err := binary.ReadUvarint(r)
		if err != nil {
			return
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return
		}
		var f agentpb.Frame
		if err := proto.Unmarshal(buf, &f); err != nil {
			return
		}
		rep := answer(f.GetReq())
		out, _ := proto.Marshal(&agentpb.Frame{Id: f.GetId(), Msg: &agentpb.Frame_Reply{Reply: rep}})
		var hdr [binary.MaxVarintLen64]byte
		m := binary.PutUvarint(hdr[:], uint64(len(out)))
		conn.Write(hdr[:m])
		conn.Write(out)
	}
}

func defaultAnswer(req *agentpb.Request) *agentpb.Reply {
	switch req.GetOp().(type) {
	case *agentpb.Request_Ping:
		return &agentpb.Reply{Ok: true, Body: &agentpb.Reply_Ping{Ping: &agentpb.PingReply{Pong: true}}}
	case *agentpb.Request_Info:
		return &agentpb.Reply{Ok: true, Body: &agentpb.Reply_Info{Info: &agentpb.InfoReply{
			Version: "test", Protocol: 2, Os: "linux", Ops: []string{"ping", "info", "exec", "job"}}}}
	case *agentpb.Request_Exec:
		return &agentpb.Reply{Ok: true, Body: &agentpb.Reply_Exec{Exec: &agentpb.ExecReply{Pid: 71}}}
	case *agentpb.Request_Job:
		return &agentpb.Reply{Ok: true, Body: &agentpb.Reply_Job{Job: &agentpb.JobReply{
			State: "exited", Code: 0, Stdout: []byte("sshd-up\n")}}}
	}
	return &agentpb.Reply{Ok: false, Error: &agentpb.Error{Code: "unknown", Message: "?"}}
}

func dialGuest(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			go fakeGuest(t, conn, defaultAnswer)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("could not dial %s", addr)
}

func TestReverseAcceptsGuestAndRunsExec(t *testing.T) {
	r, err := startReverseAgentAt("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer r.Close()
	dialGuest(t, r.ln.Addr().String())

	if _, err := r.waitConn(3 * time.Second); err != nil {
		t.Fatalf("agent never adopted: %v", err)
	}
	code, out, err := agentExec(r, "echo sshd-up", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if code != 0 || out != "sshd-up\n" {
		t.Fatalf("exec code=%d out=%q", code, out)
	}
}

func TestReverseRejectsNonAgent(t *testing.T) {
	r, err := startReverseAgentAt("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer r.Close()
	// A client that answers ping with ok:false is not adopted.
	conn, err := net.Dial("tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	go fakeGuest(t, conn, func(*agentpb.Request) *agentpb.Reply {
		return &agentpb.Reply{Ok: false, Error: &agentpb.Error{Code: "no", Message: "no"}}
	})
	if _, err := r.waitConn(500 * time.Millisecond); err == nil {
		t.Fatal("a non-agent connection was adopted")
	}
}

func TestReverseInfo(t *testing.T) {
	r, err := startReverseAgentAt("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer r.Close()
	dialGuest(t, r.ln.Addr().String())
	s, err := agentInfoString(r)
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if s == "" {
		t.Fatal("empty info")
	}
}
