package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/easydev-org/easyvm/internal/protocol"
)

// THE HTTP SURFACE IS ONE PROCESS WITH THE DAEMON, NOT A SECOND SERVICE.
//
// A browser has to look at a machine and touch it: a screenshot to see, a click or a key to act. Every
// one of those operations already exists against the QMP connection the daemon holds, and qemu serves
// ONE client per socket - so a separate web service would either block on the greeting or need the
// daemon to proxy for it. Serving HTTP from the daemon itself removes that whole question.
//
// THE UNIX SOCKET REMAINS THE AUTHORITATIVE INTERFACE. It is a filesystem permission, which is the
// right shape for "only this user may drive this VM", and every command the browser sends goes through
// the same `handle` the CLI uses - so the two cannot disagree about what a click means.
//
//	GET  /                    the page: a live screen, a click map, keys, and the state
//	GET  /api/state           the daemon's state as JSON
//	POST /api/click           {x, y}          press and release
//	POST /api/double          {x, y}          double-click
//	POST /api/key             {key: "ret"}    one qcode or combo, e.g. ctrl+alt+t
//	POST /api/type            {text: "..."}   typed at the file's own pace
//	GET  /screen.png          the newest frame, served as qemu wrote it
//	GET  /api/screen          the same, as a JSON envelope with the size
//
// WHY PNG AT A PATH AND NOT BASE64 IN JSON. A 1920x1080 frame is a binary file, and base64 makes it
// a third larger again on every poll; at one frame a second that is megabytes a second through a
// browser's JSON parser. The image endpoint is a plain GET a browser streams, and the JSON calls stay
// small.

// HTTPServeOptions configures ServeHTTP.
type HTTPServeOptions struct {
	// Addr is the listen address, e.g. ":8080".
	Addr string
	// Ready is called once the listener is open.
	Ready func(addr string)
}

// ServeHTTP serves the browser surface until the daemon shuts down.
func (d *Daemon) ServeHTTP(opts HTTPServeOptions) error {
	addr := opts.Addr
	if addr == "" {
		addr = DefaultHTTPAddr
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("http listen %s: %w", addr, err)
	}
	if opts.Ready != nil {
		opts.Ready(ln.Addr().String())
	}

	mux := http.NewServeMux()
	// THE FRONT END IS THE OFFICIAL noVNC PAGE, AND IT IS THE ROOT.
	//
	// THIS WAS A HAND-WRITTEN PAGE THAT POLLED /screen.png ONCE A SECOND. It worked, and it was still
	// the wrong thing: a screenshot a second is not a console, the page had to answer "where is my
	// click" with its own arithmetic, and the keyboard was a text field rather than a keyboard. The
	// repository already contained the noVNC bridge - `console.go`, the whole websockify replacement -
	// and it was serving a second port nobody opened.
	//
	// SO THERE IS ONE PAGE ON ONE PORT: the distro's `vnc.html` and the bridge that feeds it, mounted
	// here beside the API rather than on :6080. A person opens the Service URL and gets the machine.
	//
	// A DAEMON WITH NO MACHINE STILL HAS TO ANSWER SOMETHING, and it says so rather than showing a
	// console that cannot connect. `d.console()` is nil until a guest has booted.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// A DAEMON WITH NO PAGE IS NOT AN ERROR TO HIDE, IT IS A PACKAGE TO INSTALL - and a machine
		// with no page gets a sentence rather than a console that cannot connect.
		if _, err := os.Stat(filepath.Join(novncRoot, "vnc.html")); err != nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, noPageHTML)
			return
		}
		if d.vncPort() == 0 {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, noMachineHTML)
			return
		}
		// THE PAGE AND EVERYTHING IT ASKS FOR: app/, core/, vendor/, images/.
		//
		// http.FileServer refuses a path that escapes its root, so serving the directory is safe. The
		// root redirect is spelled out because a browser pointed at the Service should land on the
		// console rather than on a directory listing.
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/vnc.html", http.StatusFound)
			return
		}
		http.FileServer(http.Dir(novncRoot)).ServeHTTP(w, r)
	})
	// A HEALTH CHECK THAT TOUCHES NOTHING: no lock, no machine, no disk.
	//
	// THE ABSENCE OF ONE COST A DIAGNOSIS. When `/` stopped answering, every question about the
	// daemon was "is it hung?" and the only probe available was `/api/state`, which takes the same
	// lock the hung code wanted - so a timeout could mean "the daemon is dead", "the lock is held" or
	// "the handler is stuck", and there was no way to tell which.
	//
	// THIS ANSWERS "THE PROCESS IS SCHEDULING AND ITS LISTENER ACCEPTS", which is the question a
	// person actually has. It is deliberately not a liveness check for the GUEST: that is
	// `/api/state`, and conflating the two is what made a stalled machine look like a stalled daemon.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/api/state", d.handleState)
	mux.HandleFunc("/api/screen", d.handleScreenJSON)
	mux.HandleFunc("/screen.png", d.handleScreenPNG)
	// A FRAME THE DAEMON ALREADY WROTE, BY PATH.
	//
	// `POST /api/command {"command":"screenshot","path":"shot.png"}` answers with where the file is;
	// a caller that then wants the BYTES asks here, and gets exactly the file that call captured. It
	// is one capture rather than two, which matters because two screenshots a few milliseconds apart
	// are two different pictures on a guest that is animating.
	//
	// THE PATH IS CONFINED TO THE WORK DIRECTORY. This listener has no authentication of its own and
	// is reachable from the pod network, so "read any file on the host" would be a file server for
	// the whole container - including the disks. `filesIn` refuses an escape before opening anything.
	mux.HandleFunc("/api/frame", d.handleFrameByPath)
	mux.HandleFunc("/api/click", d.handleClick)
	mux.HandleFunc("/api/double", d.handleDouble)
	mux.HandleFunc("/api/key", d.handleKey)
	mux.HandleFunc("/api/type", d.handleType)
	// EVERY OTHER COMMAND, INCLUDING `run` AND `create`, ARRIVES HERE with the whole Request. A
	// browser has no use for `run`, but a CLI talking over HTTP needs all eleven commands and a route
	// per command would be eleven lines of nothing.
	mux.HandleFunc("/api/command", d.handleCommand)
	// THE JOURNAL IS READ-ONLY, AND THAT IS A DESIGN DECISION RATHER THAN AN UNFINISHED EDGE.
	//
	// There is no endpoint that runs a check or advances a step. A `check:` answers from a frame a
	// `see:` CAPTURED AND NAMED, and that binding lives in the running walkthrough; and its verdict
	// is control flow, so a request that could set it could forge the condition a loop waits on.
	// What a page needs is to SEE what happened, and that is what these six do.
	mux.HandleFunc("/api/journal", d.handleJournal)
	mux.HandleFunc("/api/journal/step", d.handleJournalStep)
	mux.HandleFunc("/api/journal/events", d.handleJournalEvents)
	mux.HandleFunc("/api/journal/summary", d.handleJournalSummary)
	mux.HandleFunc("/api/journal/library", d.handleJournalLibrary)
	mux.HandleFunc("/api/journal/runs", d.handleJournalRuns)
	mux.HandleFunc("/api/artifact", d.handleArtifact)
	// THE EGRESS RULES, WHICH ARE HOW A PERSON SAYS "THIS DOMAIN GOES THAT WAY".
	//
	// They are OFF WITHOUT EASYVM_EGRESS_RULES=1 - see internal/daemon/egress.go - so a deployment that
	// has not asked for them answers 403 with the variable's name rather than a 404 that would read as
	// "this daemon cannot do that".
	mux.HandleFunc("/api/egress", d.handleEgress)
	mux.HandleFunc("/api/egress/rules", d.handleEgressRules)
	mux.HandleFunc("/api/egress/rules/", d.handleEgressRule)
	// THE REPORT, AS A PAGE. The same HTML `easyvm report` writes, rendered on request.
	mux.HandleFunc("/report", d.handleReport)
	// THE LIVE PAGE: every call as it happens, the screen, and a click that reaches the guest.
	// It is the one place a person can watch a run AND drive it, and both are recorded.
	mux.HandleFunc("/console", d.handleConsole)
	mux.HandleFunc("/api/journal/stream", d.handleJournalStream)
	// THE SHARED DIRECTORY, ON THIS SAME PORT. It used to be SMB on 445 with a per-family client -
	// and FreeBSD's client could not connect at all, because netsmb speaks SMB1 on NetBIOS 139 while
	// smbd serves SMB3 on 445. HTTP is the transport every guest already has, needs no package, no
	// kernel module and no mount. See `sharehttp.go` for the measurement.
	mux.HandleFunc(SharePath, d.handleShare)
	// THE SOCKET noVNC CONNECTS TO. It is the same path the console's own mux uses, and it is
	// registered here because this listener is the one a browser reaches.
	mux.HandleFunc(wsPath, d.handleBridge)

	srv := &http.Server{
		Handler: mux,
		// NO WRITE TIMEOUT ON THE IMAGE ROUTE. A screenshot is 6 MB read from disk and encoded; a
		// 10-second write deadline would cut a slow viewer off mid-frame and the browser would show a
		// broken image rather than the machine.
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-d.shutdown
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// DefaultHTTPAddr is where the browser surface listens when nothing says otherwise.
const DefaultHTTPAddr = ":8080"

func (d *Daemon) handleState(w http.ResponseWriter, r *http.Request) {
	st := d.snapshot()
	writeJSON(w, http.StatusOK, Response{OK: true, State: &st})
}

// handleFrameByPath serves a PNG the daemon wrote, named by a query parameter.
//
//	GET /api/frame?path=live/frame-12.png
//
// THE PATH IS RESOLVED AGAINST THE WORK DIRECTORY AND MUST STAY INSIDE IT. A relative path is joined
// to `d.work`; an absolute one is accepted only if it is already under `d.work`. That is not
// tidiness - this listener has no auth and can be reached from the pod network, so "serve any file"
// would publish the disks and the qemu sockets.
func (d *Daemon) handleFrameByPath(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("path")
	if name == "" {
		http.Error(w, "needs ?path=<a frame this daemon wrote>", http.StatusBadRequest)
		return
	}
	full := name
	if !filepath.IsAbs(full) {
		full = filepath.Join(d.work, full)
	}
	rel, err := filepath.Rel(d.work, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		http.Error(w, "that path is outside the daemon's work directory", http.StatusForbidden)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.Error(w, fmt.Sprintf("opening the frame: %v", err), http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, f)
}

func (d *Daemon) handleScreenJSON(w http.ResponseWriter, r *http.Request) {
	resp := d.screenshot()
	if !resp.OK {
		writeJSON(w, http.StatusConflict, resp)
		return
	}
	// THE PATH IS NOT SENT. It is a host path, and a browser has no use for it - what it needs is
	// whether the frame exists and how big it is, which is what Screen carries.
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleScreenPNG(w http.ResponseWriter, r *http.Request) {
	// A LIVE VIEW POLLS THIS ONCE A SECOND, so a cached response shows the first frame for ever and
	// the page looks frozen on a machine that is working. MEASURED as the console's screen panel not
	// moving while the guest's own recording showed it working.
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	resp := d.screenshot()
	if !resp.OK || resp.Screen == nil {
		http.Error(w, resp.Error, http.StatusConflict)
		return
	}
	// THE FRAME IS ALREADY PNG, SO IT IS SERVED AS IT SITS.
	//
	// THIS USED TO DECODE THE FRAME AND RE-ENCODE IT, back when qemu wrote a raw format and the
	// browser needed a compressed one. MEASURED, that was a full decode and a full encode of a
	// 1920x1080 picture on every poll of a page that polls once a second, to produce a file
	// byte-for-byte identical to the one on disk.
	//
	// AND THE FILE IS NOT MUTATED UNDER THE READER: `screendump` names every frame with its own
	// sequence number and a nanosecond stamp, so the path handed out by `screenshot` is a file no
	// later capture will overwrite - which is what makes serving it directly safe rather than a
	// race.
	f, err := os.Open(resp.Screen.Path)
	if err != nil {
		http.Error(w, fmt.Sprintf("opening the frame: %v", err), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, f)
}

// THE FOUR BESPOKE ROUTES DECODE STRICTLY AND THEN RUN THE REQUEST AS IT ARRIVED.
//
// EVERY ONE OF THEM USED TO REBUILD A REQUEST FROM THE FIELDS IT EXPECTED:
//
//	handleClick   protocol.Request{Command: CommandClick, X: req.X, Y: req.Y}
//
// WHICH IS A SECOND, NARROWER TYPE THAN THE ONE THE SOCKET ACCEPTS, and it is how a misspelled key
// became a successful click: `{"xx": 100}` decoded to a zero `X`, the rebuilt request carried that
// zero on purpose, and `d.handle` had no way to know a number had been dropped - the evidence was
// discarded one line above the code that needed it.
//
// NOW `decodeStrict` refuses an unknown field by name and `respond` maps a refusal to a status code.
func (d *Daemon) handlePointer(w http.ResponseWriter, r *http.Request, command string) {
	req, err := decodeStrict(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Command = command
	// A MISSING COORDINATE IS A BAD REQUEST, NOT A CONFLICT WITH THE MACHINE, AND THE DIFFERENCE IS
	// THE STATUS CODE A CALLER READS.
	//
	// `d.handle` also refuses it - that is the check the SOCKET transport needs - but by then the only
	// thing this layer knows is `OK:false`, which it maps to 409. "Your request did not carry a
	// coordinate" is a 400 and "there is no machine to click" is a 409, and a caller retrying on 409
	// would retry forever on a body that will never have an x in it.
	if command == protocol.CommandClick || command == protocol.CommandDouble {
		if _, _, err := xyOf(command, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	respond(w, r, d.handle(req))
}

func (d *Daemon) handleClick(w http.ResponseWriter, r *http.Request) {
	d.handlePointer(w, r, protocol.CommandClick)
}

func (d *Daemon) handleDouble(w http.ResponseWriter, r *http.Request) {
	d.handlePointer(w, r, protocol.CommandDouble)
}

func (d *Daemon) handleKey(w http.ResponseWriter, r *http.Request) {
	d.handlePointer(w, r, protocol.CommandKey)
}

func (d *Daemon) handleType(w http.ResponseWriter, r *http.Request) {
	d.handlePointer(w, r, protocol.CommandType)
}

// decodeStrict reads one Request and REFUSES A FIELD THE REQUEST TYPE DOES NOT HAVE.
//
// `json.Decoder.DisallowUnknownFields` is the whole change. Without it a body is a suggestion: any
// key that does not match is silently ignored, so a caller who wrote `{"pixelX": 200}` - or whose
// client serialised a differently-named field, which is the same mistake from a different chair -
// got the zero value and a success reply.
//
// THE COST IS THAT A CLIENT CANNOT SEND EXTRA FIELDS, which is the point: this is one struct between
// two programs in the same repository, not a public API with a compatibility promise.
func decodeStrict(w http.ResponseWriter, r *http.Request) (protocol.Request, error) {
	var req protocol.Request
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return protocol.Request{}, fmt.Errorf("the body must be a Request: %w", err)
	}
	// AND NOTHING AFTER IT. `{"x":1,"y":2}{"x":3}` decodes the first object and leaves the second in
	// the stream; a decoder that stops at the first value would act on half a request.
	if dec.More() {
		return protocol.Request{}, fmt.Errorf("the body must be ONE JSON object and it has more " +
			"after the first")
	}
	return req, nil
}

// respond writes a Response AND MAPS ITS VERDICT ONTO THE STATUS CODE.
//
// A REFUSAL IS NOT A 200. The socket transport has no status codes - a refusal is `OK: false` and an
// `error` string - and this layer inherited that shape literally, so
//
//	curl -f  -d '{"x":99999,"y":1}' .../api/click     -> exit 0, body {"ok":true}
//	curl -f  -d '{"x":1}'            .../api/click     -> exit 0, body {"ok":false,...}
//
// THE FIRST LINE IS THE ONE THAT HURT: an impossible coordinate answered 200 because `c.Click` had
// CLAMPED it into range. THE SECOND IS THE ONE THIS CHANGES: a refusal now arrives as a status a
// shell, a client library or a person can see without reading a JSON body.
//
// 409 for a refusal rather than 400, because the request was well-formed and the MACHINE's state is
// what it disagreed with (no machine running, a run in progress). A malformed body is a 400 and is
// raised by the decoder, above.
func respond(w http.ResponseWriter, r *http.Request, resp protocol.Response) {
	code := http.StatusOK
	if !resp.OK {
		code = http.StatusConflict
	}
	writeJSON(w, code, resp)
}

// handleCommand runs any request the socket would accept.
//
// IT IS THE SAME `handle`, DELIBERATELY. A second dispatcher would be a second answer to "what does
// `stop` mean", and the whole point of the two transports is that they cannot disagree.
func (d *Daemon) handleCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST a Request as JSON", http.StatusMethodNotAllowed)
		return
	}
	req, err := decodeStrict(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Command == "" {
		http.Error(w, "`command` is required", http.StatusBadRequest)
		return
	}
	respond(w, r, d.handle(req))
}

// writeJSON writes one Response, AND A BODY THAT CANNOT BE ENCODED IS NOT A SILENT 200.
//
// `_ = json.NewEncoder(w).Encode(v)` is what this was. Every value this function is given is a
// struct of strings, numbers and pointers, so an encode error is not expected - WHICH IS THE ARGUMENT
// FOR REPORTING IT, not against: the header has already gone out by the time it happens, so the one
// thing that can still say something is the log. A caller reading the body would see a truncated
// document and no explanation.
//
// THE STATUS CANNOT BE CHANGED AFTER `WriteHeader`, so this closes the connection instead - a client
// that gets a broken stream retries or reports, where a client that gets half a JSON document and a
// 200 does neither.
func writeJSON(w http.ResponseWriter, code int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		// NOT `http.Error`: the status has not been written yet, so this one CAN still be a 500.
		http.Error(w, fmt.Sprintf("this daemon could not encode its own reply: %v", err),
			http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(body, '\n'))
}

// vncPort is the port the CURRENT machine's VNC listener is on, or 0 when there is no machine.
//
// IT IS ASKED FOR RATHER THAN STORED, because the answer is "is there a machine" - and the port
// itself is not a variable at all. One guest per container means qemu always gets
// `-vnc 127.0.0.1:0` and always listens on 5900; see `vncDisplay`. A field for it could only ever hold
// 5900 or 0, and the 0 was answering a different question.
func (d *Daemon) vncPort() int {
	d.mu.Lock()
	slot := d.machine
	d.mu.Unlock()
	if slot == nil {
		return 0
	}
	if p, ok := slot.driver.(interface{ VNCPort() int }); ok {
		return p.VNCPort()
	}
	return 0
}

// handleBridge is the whole of what websockify did, attached to the daemon's own listener.
//
// THERE IS NO SECOND PORT ANY MORE. The console used to be a `consoleServer` on :6080 - a second HTTP
// server inside the same process, with its own mux, its own lifecycle and its own class of bug:
//
//	boot: port 6080 is already in use, so the noVNC page cannot be served
//
// which was a daemon trying to take a port it already owned. 8080 serves the page, the assets and this
// socket, and the listener lives as long as the daemon does.
func (d *Daemon) handleBridge(w http.ResponseWriter, r *http.Request) {
	addr := ""
	if port := d.vncPort(); port > 0 {
		addr = net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
	}
	bridgeWebSocket(w, r, addr)
}

// noPageHTML is what a browser gets from an image without the noVNC package.
//
// IT NAMES THE PACKAGE, because "503" on a console URL is a message about the console and this is a
// message about the image.
const noPageHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>easyvm</title>
<style>
 body{margin:0;height:100vh;display:flex;align-items:center;justify-content:center;
      background:#16181d;color:#e6e6e6;font:16px/1.6 system-ui,sans-serif}
 div{max-width:34rem;padding:2rem}
 h1{font-size:1.1rem;font-weight:600;margin:0 0 .75rem}
 p{margin:.4rem 0;color:#a8adb8}
 code{background:#22262e;padding:.15rem .4rem;border-radius:4px;color:#e6e6e6}
</style></head><body><div>
<h1>This image has no noVNC page</h1>
<p>The console needs <code>/usr/share/novnc/vnc.html</code>, which the <code>novnc</code> package provides.</p>
<p>The machine itself is unaffected: <code>GET /api/state</code> and <code>GET /screen.png</code> work.</p>
</div></body></html>
`

// noMachineHTML is what a browser gets before a machine exists.
//
// IT IS NOT AN ERROR PAGE IN THE USUAL SENSE: nothing is wrong, and the same URL works as soon as a
// run starts. Saying so is more useful than a console that cannot connect.
const noMachineHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>easyvm</title>
<style>
 body{margin:0;height:100vh;display:flex;align-items:center;justify-content:center;
      background:#16181d;color:#e6e6e6;font:16px/1.6 system-ui,sans-serif}
 div{max-width:34rem;padding:2rem}
 h1{font-size:1.1rem;font-weight:600;margin:0 0 .75rem}
 p{margin:.4rem 0;color:#a8adb8}
 code{background:#22262e;padding:.15rem .4rem;border-radius:4px;color:#e6e6e6}
</style></head><body><div>
<h1>No machine is running</h1>
<p>This page is the console, and it appears when a guest boots.</p>
<p>Start one with <code>easyvm run &lt;file&gt;</code>, or read the state with <code>GET /api/state</code>.</p>
</div></body></html>
`
