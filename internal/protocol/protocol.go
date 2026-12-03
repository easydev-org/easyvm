// Package protocol is the wire format between the daemon and its clients.
//
// IT IS ITS OWN PACKAGE BECAUSE OF AN IMPORT CYCLE, NOT BECAUSE IT IS CLEANER: the client imports
// the daemon for these types, and the daemon's own tests import the client to talk to a real
// socket. Keeping the types here is what lets both directions exist without one of them being a
// copy - and a copy of the wire format is the kind of thing that disagrees the first time a field
// is added.
package protocol

import (
	"errors"
	"path/filepath"
	"time"
)

// SocketPath is where a daemon listens, given a work directory.
//
// IT IS A UNIX SOCKET AND NOT A TCP PORT. The daemon controls a machine on this host and needs no
// network exposure; a socket is a filesystem permission, which is the right shape for "only this
// user may drive this VM". It also cannot be reached by accident from another container.
func SocketPath(work string) string {
	return filepath.Join(work, "easyvm.sock")
}

var (
	// ErrNoDaemon is what a client returns when nothing answers on the socket.
	ErrNoDaemon = errors.New("no daemon is listening")
	// ErrBusy is what a client returns when the daemon refused because it was working.
	ErrBusy = errors.New("the daemon is busy")
)

type State struct {
	// Status is one of starting, running, waiting, stopping, finished, failed.
	Status string `json:"status"`
	// File is the walkthrough being driven.
	File string `json:"file,omitempty"`
	// Step is the name of the current or last step.
	Step string `json:"step,omitempty"`
	// StepIndex and StepCount place it, for "12 of 29".
	StepIndex int `json:"step_index,omitempty"`
	StepCount int `json:"step_count,omitempty"`
	// Answered are the steps that passed, in order.
	Answered []string `json:"answered,omitempty"`
	// Message is the last line worth reading, for a human.
	Message string `json:"message,omitempty"`
	// Error is why it failed, when Status is failed.
	Error string `json:"error,omitempty"`
	// SSH is host:port a client can reach the guest on, for a human.
	SSH string `json:"ssh,omitempty"`
	// Started is when this run began.
	Started time.Time `json:"started"`

	// --- THE FACTS A STEP MAY WAIT ON ------------------------------------------------
	//
	// EVERY ONE OF THESE IS ALSO A `wait_until:` CONDITION, and that is why they are in the state
	// rather than computed where they are used: a file that waits needs the same answer a person
	// reading `/api/state` does, and two implementations of "is sshd up" is how they come to disagree.
	//
	// A NIL POINTER MEANS "NOT ASKED YET OR NOT APPLICABLE" - there is no machine, so there is no
	// qemu to be running. The alternative, a zero value, cannot tell "stopped" from "never started".
	QEMU *QEMUState `json:"qemu,omitempty"`
	// SSH is whether sshd accepted a connection, not whether the port is forwarded.
	SSHReady *bool `json:"ssh_ready,omitempty"`
	// QGA is whether the guest agent answered `guest-ping`.
	QGAReady *bool `json:"qga_ready,omitempty"`
	// Console is the serial log's own state.
	Console *ConsoleState `json:"console,omitempty"`
	// Disk is the disk this machine runs on, when there is one.
	Disk *DiskState `json:"disk,omitempty"`
	// Recording is whether a sampler is writing frames.
	Recording *bool `json:"recording,omitempty"`
	// Share is whether the HTTP share answers.
	ShareReady *bool `json:"share_ready,omitempty"`
	// Frame is the last screendump this daemon knows about.
	Frame *FrameState `json:"frame,omitempty"`

	// Guest is the highest-order thing a walkthrough can wait for: did the guest finish starting?
	// It is derived, not measured - `booting` until the framebuffer changes size, then `up`.
	Guest *GuestState `json:"guest,omitempty"`
}

// QEMUState is the machine process.
type QEMUState struct {
	Running bool `json:"running"`
	// PID is the process's own pid, or 0 when nothing runs.
	PID int `json:"pid,omitempty"`
	// Phase is the daemon's slot phase: absent, starting, running, stopping.
	Phase string `json:"phase"`
}

// ConsoleState is the guest's serial log.
type ConsoleState struct {
	// Path is where the log is, on the host.
	Path string `json:"path,omitempty"`
	// Bytes is how big it is now, which is what "is it still being written" needs.
	Bytes int64 `json:"bytes"`
	// IdleSeconds is how long since it last grew. A console that has stopped is the only evidence
	// a boot with no prompt offers.
	IdleSeconds float64 `json:"idle_seconds"`
}

// DiskState is the file the machine writes to.
type DiskState struct {
	Path string `json:"path,omitempty"`
	// AllocatedMB is what the qcow2 has actually written, not its virtual size. An install grows
	// this; a disk that has stopped growing is an install that has stopped.
	AllocatedMB int64 `json:"allocated_mb"`
	// GrowRateMBps is how fast it grew over the last sample, 0 when it is quiet.
	GrowRateMBps float64 `json:"grow_rate_mbps"`
}

// FrameState is the last screendump.
type FrameState struct {
	Width  int `json:"width"`
	Height int `json:"height"`
	// AgeSeconds is how long since the frame was captured.
	AgeSeconds float64 `json:"age_seconds"`
	// Changed is whether the pixels differ from the previous frame - the cheapest "is anything
	// happening" there is, and the one a blanked screen and a frozen guest disagree about.
	Changed bool `json:"changed"`
}

// GuestState is the boot, as a name rather than a measurement.
type GuestState struct {
	// Phase is booting, or up.
	Phase string `json:"phase"`
	// Since is how long it has been in that phase.
	Since float64 `json:"since_seconds"`
}

type Request struct {
	// Command is run, status, stop, or shutdown.
	Command string `json:"command"`
	// File is the walkthrough, for `run`.
	File string `json:"file,omitempty"`
	// Work is the scratch directory, for `run`.
	Work string `json:"work,omitempty"`
	// BootDisk, Out and Port are the run facts a file cannot hold.
	BootDisk string `json:"boot_disk,omitempty"`
	Out      string `json:"out,omitempty"`
	Port     int    `json:"port,omitempty"`
	// Password is the guest account's password.
	Password string `json:"password,omitempty"`
	// Vars are the file's own variables, overridden from the command line.
	//
	// IT IS A MAP RATHER THAN MORE FIELDS, AND THAT IS THE POINT. Each stage names run facts of its
	// own - `shutdown` for a stage that must not ask macOS to power down, `disk_name` and
	// `expected_gb` for the erase step, `boot_timeout` for a loaded runner - and a struct that grew
	// a field per stage would be a second place the vocabulary lives. The file declares them; this
	// supplies values.
	Vars map[string]string `json:"vars,omitempty"`

	// --- the interactive surface -------------------------------------------------------------
	//
	// A MACHINE THAT IS RUNNING CAN BE LOOKED AT AND TOUCHED, and these fields carry that. They are
	// on the same request as `run` because it is the same daemon and the same QMP connection: the
	// alternative is a second service that would have to reach the first one's socket anyway.
	//
	//	click    X, Y                       press and release at a point
	//	double   X, Y                       one press-pair, which is what a double-click is
	//	key      Key                        one qcode, e.g. `ret`, `esc`, `ctrl+alt+t`
	//	type     Text                       a string, typed at the driver's pace
	//	screenshot                          write a frame and answer with its path and size
	//	frames                              the recording's frame files, newest last
	// X AND Y ARE DECLARED SEPARATELY BECAUSE THEY CARRY DIFFERENT TAGS. `X, Y int` with one tag
	// gives field Y the tag `x` as well - `go vet` refuses it, and it shipped because `go build`
	// does not run vet: the image's `binary` job failed on
	//
	//	internal/protocol/protocol.go:92:5: struct field Y repeats json tag "x"
	// POINTERS, SO "NO COORDINATE" IS A DIFFERENT FACT FROM "COORDINATE ZERO".
	//
	// `(0, 0)` IS THE TOP-LEFT PIXEL AND A LEGAL TARGET. As plain `int` it was indistinguishable from
	// a request that sent nothing, so
	//
	//	POST /api/click  {"x": 100, "y": 200}     both fields set
	//	POST /api/click  {}                       ALSO 0, 0 - and clicked the corner
	//
	// and a caller that misspelled the keys got a click at the top-left with `{"ok":true}`. THE
	// SECRETARY OF THE BUG IS THAT IT SUCCEEDED: there was no reading anywhere that said the two
	// numbers the request was supposed to carry had never arrived.
	//
	// WITH `*int` the daemon can refuse `nil` BY NAME, and `0` still means the corner.
	X *int `json:"x,omitempty"`
	Y *int `json:"y,omitempty"`
	// X2 AND Y2 ARE THE DRAG'S DESTINATION - absent for click and double, required for drag.
	X2   *int   `json:"x2,omitempty"`
	Y2   *int   `json:"y2,omitempty"`
	Key  string `json:"key,omitempty"`
	Text string `json:"text,omitempty"`

	// --- the v0.0.5 surface -------------------------------------------------------------------
	//
	// Disk and Args are `launch`: WHERE the machine boots from and the WHOLE qemu argument vector,
	// flat, one element per token. Nothing is derived from them - `-m`, `-smp`, the firmware and the
	// NIC model were each measured on a real guest, and a default invented here would be wrong for
	// eight of the nine distributions.
	Disk string   `json:"disk,omitempty"`
	Args []string `json:"args,omitempty"`
	// OS is the guest family - windows, linux, macos, bsd or android - and it is what makes `qga
	// exec` mean the right thing. A Windows guest has no `sh`; the agent's own `guest-exec` takes a
	// path and an argv, and "run this shell line" is `cmd.exe /c` there and `sh -c` everywhere else.
	// MEASURED need: the Windows smoke answered every shell line with
	//
	//	'cmd.exe' is not recognized ... /bin/sh: not found
	//
	// because the daemon wrapped it in `sh -c` whatever the guest was.
	OS string `json:"os,omitempty"`
	// Overlay puts a throwaway qcow2 diff in front of Disk. Absent means yes: a write straight to a
	// published disk cannot be undone.
	Overlay *bool `json:"overlay,omitempty"`
	// TimeoutSec bounds the boot wait.
	TimeoutSec int `json:"timeout_sec,omitempty"`

	// SSH is WHO TO LOG IN AS, sent on every `ssh` call. See SSHCredentials for why it is not kept.
	SSH *SSHCredentials `json:"ssh,omitempty"`

	// AgentPath and AgentBody are the `agent` command's request: a path with an optional query, and
	// a JSON body to POST. Absent body means GET. The token, when the guest has one, rides in the
	// body's caller side - this proxy adds nothing except the address, because the guest's agent is
	// on a 127.0.0.1-equivalent segment only the daemon can reach.
	AgentPath string `json:"agent_path,omitempty"`
	AgentBody string `json:"agent_body,omitempty"`
	// AgentToken is forwarded as `X-Agent-Token`. THE CALLER'S, NOT THE DAEMON'S: a guest started
	// with `-token` refuses a request without the header, and the daemon keeps no secret for the
	// same reason `ssh` takes its password on every call.
	AgentToken string `json:"agent_token,omitempty"`

	// Path and FPS are the recording's: where the mp4 goes and how often a frame is taken.
	Path string `json:"path,omitempty"`
	FPS  int    `json:"fps,omitempty"`

	// GapMS is the per-character pause for `type`. 0 means the caller said nothing and the
	// measured default applies.
	GapMS int `json:"gap_ms,omitempty"`

	// What selects which ACPI event `acpi` sends: "reset" or "power". It is a word rather than a
	// further command name because the two differ by one QMP call, and a request that names both
	// the family and the member is easier to read in an audit than two near-identical verbs.
	What string `json:"what,omitempty"`

	// Serial is the adb endpoint, `host:port`. Empty means the guest's own tap address,
	// 172.30.0.2:5555, which is what a `launch` with a tap network gives the first lease.
	Serial string `json:"serial,omitempty"`
	// Privileged asks adbd for its root path first (`Root`), for the guests that need it.
	Privileged bool `json:"privileged,omitempty"`
}

type Response struct {
	// OK is false when the request was refused, and Error says why.
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	State *State `json:"state,omitempty"`

	// Screen is the artifact a `screenshot` produced: where it was written, and how big it is.
	//
	// THE PATH IS SERVED SEPARATELY RATHER THAN INLINED, because a 1920x1080 frame is a binary file
	// and a JSON document carrying it as base64 would be a third larger on every poll. The HTTP layer
	// reads the file and answers with the bytes; this only says which file.
	Screen *Screen `json:"screen,omitempty"`

	// Output and Status are what a command INSIDE the guest answered, for `ssh` and `qga`.
	//
	// THE EXIT STATUS IS PART OF THE ANSWER. A step that ran `apt-get install` and got 100 from dpkg
	// has to be able to say so; a client that only sees the text has to parse it, which is what the
	// old engine did not do and why a failed install read as success.
	Output string `json:"output,omitempty"`
	Status int    `json:"status,omitempty"`

	// Recording is the mp4 a `stoprecording` closed.
	Recording *Recording `json:"recording,omitempty"`

	// Facts is what a `facts` call answers: the machine's own description, as words.
	//
	// A map rather than fields because these are the MACHINE's facts, not this protocol's: `os`,
	// `disk`, `disk_name`, `video`. A caller that wants to know whether the disk it booted is the
	// one it published reads them here instead of parsing a log line.
	Facts map[string]string `json:"facts,omitempty"`
}

// Recording is one encoded video.
type Recording struct {
	Path    string  `json:"path"`
	Frames  int     `json:"frames"`
	Seconds float64 `json:"seconds"`
}

// Screen is one captured frame.
type Screen struct {
	// Path is where the frame was written ON THE DAEMON's disk, when it was written at all.
	Path   string `json:"path"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	// PNG IS THE FRAME ITSELF, base64 standard-encoded.
	//
	// IT IS INLINE BECAUSE THE SEPARATE FETCH WAS A SECOND CAPTURE. `POST screenshot` followed by
	// `GET /screen.png` runs `screendump` TWICE, and on a guest that is animating - an install
	// progress bar, a fading dialog - those are two different pictures. A script that compares a
	// screen against a reference wants the one it asked for, not a neighbour a few milliseconds
	// later.
	//
	// THE COST IS A THIRD AGAIN ON THE WIRE: a 1920x1080 PNG is a few hundred KB, so the JSON is
	// under about 2 MB. That is nothing for a check a script makes once per step, and it is why the
	// browser's once-a-second live view still uses `GET /screen.png`, which streams raw PNG bytes and
	// makes its own capture. Two callers, two shapes, each paying for what it uses.
	PNG string `json:"png,omitempty"`
}

// The two MODES a daemon can be asked for, and they are different products rather than different
// flags.
//
//	`run`    A BAKE. The walkthrough runs to its last step and the machine goes away. Every CI leg in
//	         this repository does this, and that is why `defer closeDriver()` was right there.
//
//	`create` A SANDBOX. The machine starts and STAYS STARTED. There is no final step to run out: a
//	         pod is a guest you can ssh into, screenshot and type at, for as long as the caller wants
//	         it, and `destroy` is what ends it.
//
// THE DIFFERENCE IS NOT A TIMEOUT. A bake with a very long timeout still ends by running out of
// steps; a sandbox has no steps to run out of. Making them one mode with a flag would mean the
// closing behaviour depended on a duration, which is the kind of rule that is wrong on the day a
// slow install takes longer than the number.
//
// WHAT A SANDBOX STILL USES FROM THE FILE is its `boot:` - the os, the disk, the share, the video
// adapter - because that is the machine's shape and the file is where shape lives. What it does NOT
// use is the steps: a sandbox that ran a walkthrough would be a bake with extra words.
const (
	// CommandClick, CommandDouble, CommandKey, CommandType and CommandScreenshot are the interactive
	// surface: what a person at the console does, reachable over the socket so a browser can do it.
	CommandClick  = "click"
	CommandDouble = "double"
	// CommandDrag presses at (X,Y), walks the pointer to (X2,Y2) and releases - what a person does
	// to put a window somewhere. MEASURED need: manjaro's installer window was 799 px wide on one
	// run and 1025 on the next, popos' card 640 then 851 then 916, and no photograph of a window
	// survives its own size changing. Moving it first makes every later picture a picture of ONE
	// geometry.
	CommandDrag = "drag"
	// CommandMove moves the pointer and presses NOTHING - the only input that keeps a session
	// awake without any risk of activating whatever is under it.
	CommandMove       = "move"
	CommandKey        = "key"
	CommandType       = "type"
	CommandScreenshot = "screenshot"

	// CommandState answers the machine's current status (running, ssh_ready, recording, ...).
	// CommandStop releases the machine and its slot - for a `launch` machine it is `destroy`, so a
	// caller that failed mid-walkthrough has one verb to reclaim /dev/kvm.
	//
	// THEY WERE STRING LITERALS in the server's switch, which is why they were missing from this
	// list while working: a reader of the protocol could not see that the daemon answered them.
	CommandState = "state"
	CommandStop  = "stop"

	// CommandCreate starts a machine and returns; it does not run any steps.
	CommandCreate = "create"
	// CommandDestroy stops the machine and its daemon, and is the only ending a sandbox has.
	CommandDestroy = "destroy"

	// THE v0.0.5 SURFACE. `launch` replaces `run` and `create`: it takes the whole qemu argv from
	// the caller, so the engine derives nothing and the walkthrough language is gone. The rest are
	// the same operations the interactive surface already had, plus the two the guest needs.
	//
	//	launch           disk, args, ssh?, overlay?, timeout_sec?
	//	ssh              text, user, password, port?      -> status, output
	//	qga              text                             -> status, output
	//	startrecording   path, fps?
	//	stoprecording    -                                -> recording{path, frames, seconds}
	CommandLaunch         = "launch"
	CommandSSH            = "ssh"
	CommandQGA            = "qga"
	CommandStartRecording = "startrecording"
	CommandStopRecording  = "stoprecording"

	// THE MACHINE'S OWN CONTROLS, which the walkthrough language used to reach as `acpi: power`,
	// `acpi: reset`, `snapshot:` and `facts:`. That language is gone; these make the same
	// operations reachable over the socket the Python walkthroughs use.
	//
	//	acpi   what: "reset" | "power"          -> the QMP event, and nothing else
	//	facts  -                                -> the machine's own description (os, disk, video)
	//	snapshot path                           -> a named QMP snapshot of the running machine
	//
	// MEASURED need: macOS 26's first boot does not proceed until the firmware sees an ACPI reset,
	// and a caller has no way to send one. `reset` is a QMP system_reset; `power` is the ACPI
	// power-button event. Neither is a `key` or a `click`, so neither could be faked from above.
	CommandACPI     = "acpi"
	CommandFacts    = "facts"
	CommandSnapshot = "snapshot"

	// CommandADB runs ONE command over Android Debug Bridge.
	//
	//	adb   text, serial?, privileged?, timeout_sec?   -> output, status
	//
	// MEASURED need: the engine has spoken adb since `internal/adb` (`Dial`, `Run`, `Root`), but only
	// from the walkthrough language - the Python walkthroughs could not reach an Android guest at
	// all. It is stateless like `ssh`: every call dials, runs, and closes, because a daemon that
	// kept an adb session would be a daemon holding a socket to a guest that may have rebooted.
	CommandADB = "adb"

	// CommandAgent runs ONE request against the easyvm-agent inside a guest.
	//
	//	agent  text, agent_path?, agent_body?, timeout_sec?
	//	       text        the path, with an optional query: "/healthz", "/exec"
	//	       agent_body  the JSON body, posted when present, else GET
	//	       -> output (the response body), status (the HTTP status)
	//
	// IT IS A PROXY AND NOTHING MORE. easyvm-agent is one small static HTTP server that Windows,
	// Linux, the BSDs and macOS all run identically, with `/healthz`, `/exec`, `/files`, `/file`
	// and `/shutdown`. A guest that ships it needs no sshd, no account and no qemu-guest-agent -
	// which is exactly what a Windows disk had none of, and why `qga` could never reach it.
	CommandAgent = "agent"
)

// SSHCredentials is WHO TO LOG IN AS, AND IT IS SENT ON EVERY CALL RATHER THAN REMEMBERED.
//
// IT WAS A FIELD OF THE DRIVER, set once from the walk's `ssh_user:` and the `--password` flag, so
// the daemon held one account for the life of the machine. Two things broke that: the walkthrough
// language is gone, so there is no `ssh_user:` to read; and a stage that needs `root` after using
// `vmuser` had no way to say so.
//
// KEEPING IT STATELESS IS ALSO THE SAFER SHAPE: a daemon that remembers a password is a daemon that
// can authenticate a request nobody sent.
type SSHCredentials struct {
	User     string `json:"user"`
	Password string `json:"password"`
	// Port is the FORWARDED port on the host, 2222 by default. The guest's sshd listens on 22; the
	// published port exists for anything outside the container.
	Port int `json:"port,omitempty"`
}
