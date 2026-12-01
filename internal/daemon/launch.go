package daemon

// THE v0.0.5 SURFACE: `launch` AND FRIENDS.
//
// = WHAT CHANGED AND WHY ================================================================
//
// The engine used to have two entry points, `run` (drive a `.walk` file to its last step) and
// `create` (boot a machine and keep it). Both read a YAML file, and that file was a second language:
// its own verbs, its own `when:`/`until:` gates, its own OCR and its own image comparison.
//
// v0.0.5 deletes the language. A walkthrough is a Python script in another container; it sends this
// daemon qemu arguments, clicks, keys, an `ssh` command and its credentials, and every decision
// (what to wait for, whether a screen matches, how the disk is compressed) lives in that script.
// The daemon is left with what only the daemon can do:
//
//	launch            start qemu from a WHOLE argv the caller wrote
//	ssh / qga         run one command inside the guest
//	start/stoprecord  sample the screen and encode the mp4
//	screenshot/click/type/key   already here, unchanged in spirit
//
// = THE ONE CREDENTIAL RULE ============================================================
//
// `ssh` TAKES THE USER AND THE PASSWORD ON EVERY CALL. The daemon does not keep one, and the
// `ssh` endpoint never consults a driver session: it dials, runs, and closes. A daemon that
// remembered a password would be a daemon that could authenticate a request nobody sent.
//
// `launch` MAY carry credentials, and they are used for exactly one thing: the background probe
// that answers `ssh_ready` in `/api/state`. They are not used to serve an `ssh` request. A caller
// that omits them gets no probe and polls with real `ssh` calls instead.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/easydev-org/easyvm/internal/adb"
	"github.com/easydev-org/easyvm/internal/guest"
	"github.com/easydev-org/easyvm/internal/protocol"
	"github.com/easydev-org/easyvm/internal/run"
)

// launch boots the machine the caller described and leaves it running.
//
// IT DOES NOT WAIT FOR A PROMPT. `launch` returns as soon as qemu published its QMP socket; the
// caller waits for ssh with `ssh` calls of its own, because a wait with a deadline is control flow
// and control flow lives in the Python script. `timeout_sec` bounds how long the BOOT may take to
// produce a live qemu, not how long the guest may take to reach a desktop.
func (d *Daemon) launch(req Request) Response {
	if req.Disk == "" {
		return Response{OK: false, Error: "`launch` needs `disk`: the file the machine boots from"}
	}
	if len(req.Args) == 0 {
		return Response{OK: false, Error: "`launch` needs `args`: the whole qemu argument vector, " +
			"flat, one element per token. Nothing is derived - a default invented here would be " +
			"wrong for eight of the nine distributions"}
	}
	disk := req.Disk
	if !filepath.IsAbs(disk) {
		disk = filepath.Join(d.work, disk)
	}
	if fi, err := os.Stat(disk); err != nil {
		return Response{OK: false, Error: fmt.Sprintf("no disk at %s: %v", disk, err)}
	} else if fi.IsDir() {
		return Response{OK: false, Error: fmt.Sprintf("%s is a directory; `disk` must be a file", disk)}
	}

	slot, err := d.reserve(ownerLaunch)
	if err != nil {
		st := d.snapshot()
		return Response{OK: false, Error: err.Error(), State: &st}
	}

	// The account, when the caller sent one, is for the probe only - see the file comment.
	user, password := "", ""
	if req.SSH != nil {
		user, password = req.SSH.User, req.SSH.Password
	}
	port := 2222
	if req.SSH != nil && req.SSH.Port > 0 {
		port = req.SSH.Port
	}

	drv, closeDriver, err := newDriverCore(d, nil, d.work, disk, port, user, password, nil)
	if err != nil {
		d.abandonSlot(slot, err)
		return Response{OK: false, Error: fmt.Sprintf("the machine could not be prepared: %v", err)}
	}
	concrete, ok := drv.(*Driver)
	if !ok {
		closeDriver()
		d.abandonSlot(slot, nil)
		return Response{OK: false, Error: "this daemon built a driver it cannot launch"}
	}

	// THE ARGV IS VERBATIM: the caller named `-machine`, the firmware, the devices and the serial
	// file. The engine contributes only its own QMP and VNC sockets.
	overlay := true
	if req.Overlay != nil {
		overlay = *req.Overlay
	}
	spec := run.BootSpec{
		Disk:      disk,
		Args:      req.Args,
		Verbatim:  true,
		NoOverlay: !overlay,
		Dir:       d.work,
	}
	if err := concrete.Machine().Boot(spec); err != nil {
		closeDriver()
		d.abandonSlot(slot, err)
		return Response{OK: false, Error: fmt.Sprintf("boot: %v", err)}
	}

	if err := d.publish(slot, concrete, closeDriver); err != nil {
		closeDriver()
		d.abandonSlot(slot, err)
		return Response{OK: false, Error: err.Error()}
	}

	d.mu.Lock()
	d.st.Status = "running"
	d.st.Message = "the machine is up and stays up until `stop`"
	d.st.Disk = &protocol.DiskState{Path: disk}
	if t := concrete.SSHTarget(); t.User != "" && t.Port != 0 {
		d.st.SSH = fmt.Sprintf("%s@%s:%d", t.User, t.Host, t.Port)
	}
	st := d.st
	d.mu.Unlock()

	concrete.Log(fmt.Sprintf("  launched %s", filepath.Base(disk)))
	return Response{OK: true, State: &st}
}

// abandonSlot clears a reservation whose boot failed, WITHOUT touching a machine (there is none).
//
// IT KEEPS THE REASON. MEASURED on run 46181878019: a `launch` that failed BEFORE qemu was started
// left `status: failed` and `qemu: {running: null}`, and the state carried no `error` - because this
// function only set the status. A reader could see that it failed and not why, and the actual
// sentence had gone to the daemon's stderr, which is a `services:` sibling's log that the job never
// prints.
func (d *Daemon) abandonSlot(slot *machineSlot, reason error) {
	d.mu.Lock()
	if d.machine == slot {
		d.machine = nil
	}
	d.st.Status = "failed"
	if reason != nil {
		d.st.Error = reason.Error()
		d.st.Message = "the machine could not be started"
	}
	d.mu.Unlock()
}

// sshOne runs one command inside the guest WITH THE CALLER'S OWN CREDENTIALS.
//
// IT DIALS AND CLOSES ON EVERY CALL. There is no session cache here, and that is deliberate: the
// requirement is that a password never outlives the request that carried it. The cost is one TCP
// connect and one authentication per command; a script that runs a hundred commands pays a hundred
// authentications, which is a few seconds in total and removes a whole class of stale-state bugs.
func (d *Daemon) sshOne(req Request) Response {
	if req.Text == "" {
		return Response{OK: false, Error: "`ssh` needs `text`: the command to run in the guest"}
	}
	if req.SSH == nil || req.SSH.User == "" || req.SSH.Password == "" {
		return Response{OK: false, Error: "`ssh` needs `ssh.user` and `ssh.password` on every call; " +
			"the daemon does not keep an account"}
	}
	if _, err := d.runningMachine(); err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	port := req.SSH.Port
	if port <= 0 {
		port = 2222
	}
	target := guest.Target{Host: "172.30.0.1", Port: port, User: req.SSH.User,
		Password: req.SSH.Password}
	timeout := 120 * time.Second
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}
	client, err := guest.Dial(target, 30*time.Second)
	if err != nil {
		return Response{OK: false, Error: fmt.Sprintf("ssh %s@%s:%d: %v", target.User, target.Host,
			target.Port, err)}
	}
	defer client.Close()
	res, err := client.Run(req.Text, timeout)
	if err != nil {
		// A GUEST THAT WENT DOWN MID-COMMAND IS NOT A REFUSAL - AND A TIMEOUT STILL IS ONE.
		//
		// MEASURED on popos (run 46169418712): the stage's last step is
		// `printf ... | sudo -S poweroff`, and the ssh channel dies AS THE GUEST GOES DOWN, before
		// sshd can report an exit status. The daemon answered
		//
		//	409 {"ok":false,"error":"ssh: wait: remote command exited without exit status or exit signal"}
		//
		// on a machine that had done exactly what it was asked, and every later step - wait for the
		// machine to stop, compress, publish - was skipped for a `poweroff` that worked.
		//
		// ONLY THE "CHANNEL DIED" SHAPE IS TREATED THIS WAY. A command that did not finish in its
		// timeout is a real refusal, because the guest was alive and not answering; a refusal to
		// authenticate is a refusal; a dial failure never reached the command at all. The sentence
		// each of those produces is distinctive and is matched here rather than guessed.
		msg := err.Error()
		if !channelDied(msg) {
			return Response{OK: false, Error: msg, Output: res.Combined(), Status: res.Status}
		}
		return Response{OK: true, Output: res.Combined() +
			"\n[the ssh channel closed before an exit status; that is what a guest going down does]",
			Status: 0}
	}
	// A NON-ZERO STATUS IS AN ANSWER, NOT A REFUSAL. The caller gets `ok: true` with the status,
	// because "the command exited 100" is something a script decides about.
	return Response{OK: true, Output: res.Combined(), Status: res.Status}
}

// adbOne runs one command over Android Debug Bridge, and it is stateless for the reason `ssh` is.
//
// MEASURED need: `internal/adb` has spoken the protocol since the walkthrough language, but the
// socket the Python legs use had no `adb` verb at all, so an Android guest could be booted and then
// not touched. The default endpoint is the guest's own lease on the tap (172.30.0.2:5555), which is
// the address a `launch` with a tap network gives it.
//
// IT DIALS, RUNS AND CLOSES ON EVERY CALL. A daemon that kept the connection would hold a socket to
// a guest that reboots during an install - and adb's own reconnect dance is exactly the state this
// avoids keeping.
func (d *Daemon) adbOne(req Request) Response {
	if req.Text == "" {
		return Response{OK: false, Error: "`adb` needs `text`: the shell command to run in the guest"}
	}
	if _, err := d.runningMachine(); err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	addr := req.Serial
	if addr == "" {
		addr = "172.30.0.2:5555"
	}
	host, port := addr, 5555
	if i := strings.LastIndexByte(addr, ':'); i >= 0 {
		host = addr[:i]
		if _, err := fmt.Sscanf(addr[i+1:], "%d", &port); err != nil {
			return Response{OK: false, Error: fmt.Sprintf("adb serial %q: the port after ':' is "+
				"not a number", addr)}
		}
	}
	timeout := 120 * time.Second
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}
	client, err := adb.Dial(host, port, 20*time.Second)
	if err != nil {
		return Response{OK: false, Error: fmt.Sprintf("adb %s: %v", addr, err)}
	}
	defer client.Close()
	if req.Privileged {
		if _, err := client.Root(timeout); err != nil {
			// A GUEST THAT REFUSES ROOT IS NOT A BROKEN GUEST - `Root` documents that a guest with
			// ro.adb.secure and no `su` answers it by restarting into the same uid. So this is
			// reported and the command still runs, which is what the walkthrough's own step does.
			// The output of the run below is the answer that matters.
			_ = err
		}
	}
	out, code, err := client.Run(req.Text, timeout)
	if err != nil {
		return Response{OK: false, Error: fmt.Sprintf("adb run: %v", err), Output: out, Status: code}
	}
	// A NON-ZERO STATUS IS AN ANSWER, NOT A REFUSAL - the same rule as `ssh`.
	return Response{OK: true, Output: out, Status: code}
}

// channelDied reports whether an ssh error means THE CHANNEL WENT AWAY rather than the command
// failing. Kept as its own function so the three refusals that must NOT be swallowed are testable.
func channelDied(msg string) bool {
	return strings.Contains(msg, "exited without exit status") ||
		strings.Contains(msg, "closed the connection while running")
}

// qgaOne runs one guest-agent command. `text` is the agent's command name followed by arguments.
//
// The guest agent speaks JSON and this endpoint is for the cases ssh cannot reach; keeping the
// shape minimal is honest: we support `ping`, `info` and `exec`, which are the three the pipeline
// uses.
func (d *Daemon) qgaOne(req Request) Response {
	if req.Text == "" {
		return Response{OK: false, Error: "`qga` needs `text`, e.g. `ping` or `exec id -un`"}
	}
	if _, err := d.runningMachine(); err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	sock := filepath.Join(d.work, "qga.sock")
	fields := strings.Fields(req.Text)
	switch fields[0] {
	case "ping":
		if err := qgaPing(sock); err != nil {
			return Response{OK: false, Error: fmt.Sprintf("qga ping: %v", err)}
		}
		return Response{OK: true, Output: "ok\n"}
	case "info":
		out, err := qgaInfo(sock)
		if err != nil {
			return Response{OK: false, Error: fmt.Sprintf("qga info: %v", err)}
		}
		return Response{OK: true, Output: out}
	case "exec":
		if len(fields) < 2 {
			return Response{OK: false, Error: "`qga exec` needs a command line"}
		}
		code, out, err := qgaExec(sock, fields[1:], 120*time.Second)
		if err != nil {
			return Response{OK: false, Error: fmt.Sprintf("qga exec: %v", err)}
		}
		return Response{OK: true, Output: out, Status: code}
	}
	return Response{OK: false, Error: fmt.Sprintf("`qga` does not know %q; it knows ping, info and "+
		"exec", fields[0])}
}

// runningMachine refuses a request that needs a machine, naming the slot's own phase.
func (d *Daemon) runningMachine() (*machineSlot, error) {
	slot, phase := d.slot()
	if slot == nil || phase == slotAbsent {
		return nil, fmt.Errorf("no machine is running")
	}
	if phase != slotRunning || slot.driver == nil {
		return nil, fmt.Errorf("the machine is %s; retry in a moment", phase)
	}
	return slot, nil
}

// --- the recording ---------------------------------------------------------------------

// recording is one mp4 being written from frames sampled off the live machine.
//
// SAMPLING IS THE DAEMON'S JOB and it is here rather than in Python for one reason: a screenshot a
// second has to come from the same QMP connection that owns the machine, and a client polling
// `screenshot` would compete with its own clicks for that connection. The frames are staged and
// encoded when the recording stops, so a failed walk still leaves the pictures it captured.
type recording struct {
	mu      sync.Mutex
	path    string
	width   int
	height  int
	stop    chan struct{}
	done    chan struct{}
	frames  int
	missed  int
	started time.Time
	err     error
}

var (
	recordMu   sync.Mutex
	recordLive *recording
)

func (d *Daemon) startRecording(req Request) Response {
	if req.Path == "" {
		return Response{OK: false, Error: "`startrecording` needs `path`: where the mp4 goes"}
	}
	slot, err := d.runningMachine()
	if err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	drv, ok := slot.driver.(*Driver)
	if !ok {
		return Response{OK: false, Error: "this daemon built a driver it cannot record"}
	}

	recordMu.Lock()
	defer recordMu.Unlock()
	if recordLive != nil {
		return Response{OK: false, Error: "a recording is already running; `stoprecording` first"}
	}
	path := req.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(d.work, path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	r := &recording{path: path, stop: make(chan struct{}), done: make(chan struct{}),
		started: time.Now()}
	recordLive = r
	go r.run(drv, req.FPS)
	return Response{OK: true}
}

func (d *Daemon) stopRecording() Response {
	recordMu.Lock()
	r := recordLive
	recordLive = nil
	recordMu.Unlock()
	if r == nil {
		return Response{OK: false, Error: "no recording is running"}
	}
	close(r.stop)
	<-r.done
	if r.err != nil {
		return Response{OK: false, Error: r.err.Error()}
	}
	secs := time.Since(r.started).Seconds()
	r.mu.Lock()
	frames := r.frames
	r.mu.Unlock()
	return Response{OK: true, Recording: &protocol.Recording{Path: r.path, Frames: frames,
		Seconds: secs}}
}

func (r *recording) run(drv *Driver, fps int) {
	defer close(r.done)
	if fps <= 0 {
		fps = 1
	}
	// THE LARGEST FRAME SETS THE SIZE, NOT THE FIRST ONE.
	//
	// MEASURED, and it is the bug that made every reference picture unusable: the FIRST frame is
	// qemu's firmware, which draws at 1280x800 (or 640x480), while the guest - once its driver has
	// taken the virtio-gpu EDID - draws at 1920x1080. Sizing the whole video from the FIRST frame
	// meant a 1920x1080 install was recorded at 1280x800 with every later frame SQUASHED into it, so
	// the mp4 could never be a source for a page picture: an identical screen differed by 0.12.
	//
	// The sampling loop below already collects the frames; this only has to know the biggest size any
	// of them has before it encodes. The first frame is read here to fail EARLY when the machine never
	// came up, and the real size is taken from the frames at encode time.
	first, err := drv.Frame()
	if err != nil {
		r.err = fmt.Errorf("the first frame could not be captured: %v", err)
		return
	}
	w, h := first.Size()
	if w <= 0 || h <= 0 {
		w, h = 1920, 1080
	}
	r.mu.Lock()
	r.width, r.height = w, h
	r.frames = 1
	r.mu.Unlock()

	frames := []string{first.Path()}
	ticker := time.NewTicker(time.Duration(1000/fps) * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			r.encode(frames)
			return
		case <-ticker.C:
			f, err := drv.Frame()
			if err != nil {
				r.mu.Lock()
				r.missed++
				r.mu.Unlock()
				continue
			}
			frames = append(frames, f.Path())
			fw, fh := f.Size()
			r.mu.Lock()
			r.frames = len(frames)
			// THE LARGEST FRAME SO FAR. A guest that starts at the firmware's 1280x800 and moves to
			// 1920x1080 when its driver loads must be RECORDED at 1920x1080 - the smaller size would
			// squash every later frame, and the video is the evidence a failure is read from.
			if fw > r.width || fh > r.height {
				r.width, r.height = fw, fh
			}
			r.mu.Unlock()
		}
	}
}

// encode writes the mp4, staging every frame as one uniform size first.
//
// THE STAGING IS THE SAME MEASUREMENT THE OLD ENGINE MADE: image2 takes its stream size from the
// first file it reads, so a 640x480 boot menu followed by 1920x1080 desktops produces a 640x480
// video unless every frame is normalised before the encoder sees it.
func (r *recording) encode(frames []string) {
	stage := filepath.Join(filepath.Dir(r.path), "rec-frames")
	defer os.RemoveAll(stage)
	if err := os.MkdirAll(stage, 0o755); err != nil {
		r.err = err
		return
	}
	w, h := r.width, r.height
	n := 0
	for _, src := range frames {
		dst := filepath.Join(stage, fmt.Sprintf("frame-%04d.jpg", n))
		cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-i", src,
			"-vf", fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,"+
				"pad=%d:%d:(ow-iw)/2:(oh-ih)/2", w, h, w, h),
			"-q:v", "4", dst)
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Printf("  recording: could not convert %s: %s\n", filepath.Base(src),
				firstLine(string(out)))
			continue
		}
		n++
	}
	if n == 0 {
		r.err = fmt.Errorf("no frame could be converted, so there is no video")
		return
	}
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "warning", "-nostdin", "-y",
		"-framerate", "1", "-start_number", "0",
		"-i", filepath.Join(stage, "frame-%04d.jpg"),
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-movflags", "+faststart", r.path)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.err = fmt.Errorf("ffmpeg: %v (%s)", err, firstLine(string(out)))
		return
	}
	fmt.Printf("  recording: %d frame(s) -> %s\n", n, r.path)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
