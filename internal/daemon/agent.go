package daemon

// THE `agent` COMMAND: ONE REQUEST TO THE easyvm-agent INSIDE A GUEST, OVER THE REVERSE CHANNEL.
//
// = WHY THIS IS NO LONGER AN HTTP PROXY ==================================================
//
// It used to dial `http://172.30.0.2:47590` - an INBOUND connection into the guest. The pipeline is
// NAT-ONLY now: nothing outside can open a connection into the guest without a per-port DNAT, so
// that shape only ever worked because the tap is a plain bridge inside the container (not real NAT).
// The guest's easyvm-agent now DIALS OUT to the daemon at boot (reverse.go), and this command sends
// the request over that accepted connection using the same length-prefixed protocol.
//
// = THE REQUEST IS STILL CALLER-SHAPED ==================================================
//
// The `agent` command keeps its old contract - a path plus an optional JSON body - because callers
// already speak it. But the easyvm-agent PROTOCOL is op-based (`ping`/`info`/`exec`/`file.*`), not
// HTTP-paths, so this maps the small set of paths the pipeline uses onto ops. A path this build does
// not know is refused with a sentence naming the ops it does (`info` lists them), rather than being
// passed through to an endpoint that does not exist on the reverse protocol.
//
// = WHY THERE IS NO TOKEN PARAMETER ANY MORE ============================================
//
// The token is the LISTENER's: the guest presents it in every frame's `auth` (reverse.go holds it).
// A caller that wanted to override the token per request had the wrong idea of where the secret
// lives - the daemon owns the channel and its secret; the caller never did.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// parseExecBody reads an `/exec` body: {"sh":"a shell line"} or {"argv":["prog","arg"]}. Exactly one
// must be present, which is the same contract easyvm-agent's `exec` op enforces - so a body this
// daemon accepts is a body the agent will run.
func parseExecBody(body string) (shell string, argv []string, err error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", nil, fmt.Errorf("`/exec` needs a body: {\"sh\":\"...\"} or {\"argv\":[...]}")
	}
	var req struct {
		Sh   string   `json:"sh"`
		Argv []string `json:"argv"`
	}
	if e := json.Unmarshal([]byte(body), &req); e != nil {
		return "", nil, fmt.Errorf("the /exec body is not JSON: %w", e)
	}
	if req.Sh == "" && len(req.Argv) == 0 {
		return "", nil, fmt.Errorf("`/exec` needs `sh` or `argv`")
	}
	return req.Sh, req.Argv, nil
}

// agentOne serves one `agent` request over the machine's reverse channel.
//
//	text        the path, one of: /healthz, /exec (body = {"sh":..} or {"argv":[..]}), /info
//	agent_body  the JSON body to send, when the op takes one
//
// THE ANSWER IS THE AGENT'S OWN: an `exec` gives back the command's combined output, and its exit
// status becomes `Status`, so the caller reads the same {code,stdout,stderr}-equivalent it did with
// HTTP - just without a port in between.
func (d *Daemon) agentOne(req Request) Response {
	path := strings.TrimSpace(req.Text)
	if path == "" {
		return Response{OK: false, Error: "`agent` needs `text`: a path such as /healthz or /exec"}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	slot, err := d.runningMachine()
	if err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	if slot.reverse == nil {
		return Response{OK: false, Error: "this machine has no reverse agent listener; it was " +
			"launched without the agent channel"}
	}

	timeout := 120 * time.Second
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}

	switch path {
	case "/healthz":
		if err := agentPing(slot.reverse); err != nil {
			return Response{OK: false, Error: fmt.Sprintf("agent healthz: %v", err)}
		}
		return Response{OK: true, Output: `{"ok":true}`, Status: 200}

	case "/info":
		out, err := agentInfoString(slot.reverse)
		if err != nil {
			return Response{OK: false, Error: fmt.Sprintf("agent info: %v", err)}
		}
		return Response{OK: true, Output: out, Status: 200}

	case "/exec":
		shell, argv, perr := parseExecBody(req.AgentBody)
		if perr != nil {
			return Response{OK: false, Error: perr.Error()}
		}
		code, out, err := agentExec(slot.reverse, shell, argv, timeout)
		if err != nil {
			return Response{OK: false, Error: fmt.Sprintf("agent exec: %v", err)}
		}
		return Response{OK: true, Output: out, Status: code}

	case "/shutdown":
		mode := shutdownMode(req.AgentBody)
		if err := agentShutdown(slot.reverse, mode, timeout); err != nil {
			return Response{OK: false, Error: fmt.Sprintf("agent shutdown: %v", err)}
		}
		return Response{OK: true, Output: `{"shutting_down":true}`, Status: 200}
	}
	return Response{OK: false, Error: fmt.Sprintf("`agent` does not serve %q over the reverse "+
		"protocol; it serves /healthz, /info and /exec (the easyvm-agent v1 ops are ping, info, exec, "+
		"job, kill, file.get, file.put, shutdown)", path)}
}
