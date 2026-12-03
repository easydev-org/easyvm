package daemon

// THE `agent` COMMAND: ONE HTTP REQUEST TO THE easyvm-agent INSIDE A GUEST.
//
// = WHY A PROXY AND NOT ANOTHER GUEST TRANSPORT ==========================================
//
// easyvm-agent (github.com/easydev-org/easyvm-agent) is ONE static Go binary that serves a tiny
// HTTP API - `/healthz`, `/exec`, `/files`, `/file`, `/shutdown` - and builds for Windows, Linux,
// the BSDs and macOS from the same source. That is the point: a guest that ships it needs no sshd,
// no account, no qemu-guest-agent and no virtio-serial driver, which is exactly what a Windows
// disk had none of and why `qga` could never reach it (four rounds of `guest-ping` timing out on a
// guest whose desktop was plainly up).
//
// THE GUEST IS ON THE TAP BRIDGE AT A FIXED ADDRESS, and the daemon is the machine that owns that
// bridge, so the daemon can dial it directly. `adbOne` already does exactly this at
// `172.30.0.2:5555`; this is the same shape at the agent's port.
//
// WHY NOT `hostfwd`: the Windows legs use a tap with DNAT (`applyForwards`), not qemu user-mode
// network, so qemu's `hostfwd` is not in play. A DNAT of 47590 is possible (`Up` takes extra
// ports) but it would put the agent on the bridge for every context that can reach 172.30.0.1 -
// the daemon dialling its own guest needs no such exposure.

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	// THE AGENT'S DEFAULT PORT is easyvm-agent's own (`defaultPort = 47590`). A guest that runs it
	// with another `-port` is rare enough that the default is the whole story; `agent_port` would
	// be a second place to keep in step, and there is one guest per daemon.
	agentDefaultPort = 47590
	// THE GUEST'S FIXED ADDRESS ON THE BRIDGE, the same constant `adbOne` defaults to.
	agentGuestIP = "172.30.0.2"
)

// agentOne serves one `agent` request by making the same request to the guest's agent.
//
//	text        the path and query: "/healthz", "/exec", "/file?path=..."
//	agent_body  the JSON body to POST; empty means GET
//
// THE RESPONSE IS PASSED THROUGH AS THE GUEST SENT IT: its status becomes `status`, its body
// becomes `output`. A caller that asked `/exec` gets `{code,stdout,stderr}` back verbatim, so the
// Python side parses the agent's own contract and this proxy invents nothing.
func (d *Daemon) agentOne(req Request) Response {
	path := strings.TrimSpace(req.Text)
	if path == "" {
		return Response{OK: false, Error: "`agent` needs `text`: a path such as /healthz or /exec"}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if _, err := d.runningMachine(); err != nil {
		return Response{OK: false, Error: err.Error()}
	}

	port := agentDefaultPort
	timeout := 120 * time.Second
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}
	// THE SOCKET TIMEOUT IS THE WHOLE BUDGET, NOT A PER-OPERATION ONE. `/exec` on a guest can run a
	// slow command (`ver` is instant, but a future caller may run something that is not), and the
	// client's own timeout is the one that decides how long to wait - this must not cut it short.
	addr := net.JoinHostPort(agentGuestIP, fmt.Sprint(port))
	client := &http.Client{Timeout: timeout}

	var body io.Reader
	method := http.MethodGet
	if strings.TrimSpace(req.AgentBody) != "" {
		method = http.MethodPost
		body = strings.NewReader(req.AgentBody)
	}
	httpReq, err := http.NewRequest(method, "http://"+addr+path, body)
	if err != nil {
		return Response{OK: false, Error: fmt.Sprintf("agent %s: %v", path, err)}
	}
	if method == http.MethodPost {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	// THE TOKEN IS THE CALLER'S, NOT THE DAEMON'S. A guest launched with `-token` refuses a request
	// without `X-Agent-Token`; the caller that knows the token passes it on the request and this
	// proxy forwards the header unchanged. The daemon holding no secret is the same rule `ssh`
	// follows: it is not a store of credentials.
	if t := req.AgentToken; t != "" {
		httpReq.Header.Set("X-Agent-Token", t)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return Response{OK: false, Error: fmt.Sprintf("agent %s at %s: %v. The guest must be running "+
			"easyvm-agent (see its README: one static binary, started at boot); nothing else on that "+
			"port answers this API", path, addr, err)}
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	// A NON-2xx IS STILL AN ANSWER, NOT A TRANSPORT FAILURE: `/exec` answers 200 with a non-zero
	// `code` field, and a 403 is "wrong or missing token" - both are facts the caller reads.
	return Response{OK: true, Output: string(out), Status: resp.StatusCode}
}