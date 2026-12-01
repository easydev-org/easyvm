package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/easydev-org/easyvm/internal/protocol"
)

// LAUNCH REFUSES BY NAME, BEFORE IT TOUCHES A DISK OR A SLOT.
//
// A `launch` with no argv is the mistake a Python caller makes when it builds the list from a spec
// that came back empty - and if that reached qemu the answer would be "qemu exited", which names
// nothing. The refusal names the field and says what it is.
func TestLaunchRefusesWithoutArgs(t *testing.T) {
	d := &Daemon{work: t.TempDir()}
	resp := d.handle(Request{Command: protocol.CommandLaunch, Disk: "disk.qcow2"})
	if resp.OK {
		t.Fatal("a launch with no args must be refused")
	}
	if !strings.Contains(resp.Error, "args") {
		t.Fatalf("the refusal should name `args`; got %q", resp.Error)
	}
}

func TestLaunchRefusesWithoutDisk(t *testing.T) {
	d := &Daemon{work: t.TempDir()}
	resp := d.handle(Request{Command: protocol.CommandLaunch, Args: []string{"-m", "1"}})
	if resp.OK {
		t.Fatal("a launch with no disk must be refused")
	}
	if !strings.Contains(resp.Error, "disk") {
		t.Fatalf("the refusal should name `disk`; got %q", resp.Error)
	}
}

// THE CREDENTIALS ARE REQUIRED ON EVERY `ssh` CALL, AND THE REFUSAL SAYS SO.
//
// This is the rule the whole design turns on - the daemon keeps no account - so a request that forgot
// them must be told which field is missing rather than being dialled with an empty password and
// failing as "unable to authenticate".
func TestSSHRefusesWithoutCredentials(t *testing.T) {
	d := &Daemon{work: t.TempDir()}
	for _, c := range []struct {
		name string
		req  Request
	}{
		{"nothing", Request{Command: protocol.CommandSSH, Text: "id -un"}},
		{"no password", Request{Command: protocol.CommandSSH, Text: "id -un",
			SSH: &protocol.SSHCredentials{User: "vmuser"}}},
		{"no user", Request{Command: protocol.CommandSSH, Text: "id -un",
			SSH: &protocol.SSHCredentials{Password: "admin1"}}},
	} {
		resp := d.handle(c.req)
		if resp.OK {
			t.Fatalf("%s: an ssh with no credentials must be refused", c.name)
		}
		if !strings.Contains(resp.Error, "ssh.user") && !strings.Contains(resp.Error, "ssh.password") {
			t.Fatalf("%s: the refusal should name the credentials; got %q", c.name, resp.Error)
		}
	}
}

// A COMMAND THAT NEEDS A MACHINE IS REFUSED WHEN THERE IS NONE, RATHER THAN PANICKING ON A NIL SLOT.
func TestSSHWithoutAMachineIsRefused(t *testing.T) {
	d := &Daemon{work: t.TempDir()}
	resp := d.handle(Request{Command: protocol.CommandSSH, Text: "id -un",
		SSH: &protocol.SSHCredentials{User: "vmuser", Password: "admin1"}})
	if resp.OK {
		t.Fatal("an ssh with no machine must be refused")
	}
	if !strings.Contains(resp.Error, "no machine") {
		t.Fatalf("the refusal should say there is no machine; got %q", resp.Error)
	}
}

func TestRecordingNeedsAMachine(t *testing.T) {
	d := &Daemon{work: t.TempDir()}
	resp := d.handle(Request{Command: protocol.CommandStartRecording, Path: "run.mp4"})
	if resp.OK {
		t.Fatal("a recording with no machine must be refused")
	}
	resp = d.handle(Request{Command: protocol.CommandStopRecording})
	if resp.OK {
		t.Fatal("stopping a recording that never started must be refused")
	}
}

// THE NEW VERBS ARE IN THE REFUSAL'S LIST, so a caller that mistyped one is told which exist.
func TestTheRefusalListsTheV05Verbs(t *testing.T) {
	d := &Daemon{work: t.TempDir()}
	resp := d.handle(Request{Command: "teleport"})
	for _, want := range []string{"launch", "ssh", "qga", "startrecording", "stoprecording"} {
		if !strings.Contains(resp.Error, want) {
			t.Fatalf("the refusal should list %q; got %q", want, resp.Error)
		}
	}
}

// A GUEST GOING DOWN MID-COMMAND IS AN ANSWER, NOT A REFUSAL.
//
// MEASURED on popos (run 46169418712): the stage's last step powers the guest off over ssh, the
// channel dies as the guest goes, and the daemon answered 409 on a machine that had done exactly
// what it was asked - so every later step was skipped for a `poweroff` that worked.
//
// THE THREE REFUSALS THAT MUST NOT BE SWALLOWED ARE NAMED HERE TOO, because the fix is a string
// match and a string match that is too wide is worse than none: a timeout is a guest that stayed
// alive and stopped answering, and a refusal is a guest that does not accept the account.
func TestOnlyAChannelDeathIsTreatedAsSuccess(t *testing.T) {
	for _, c := range []struct {
		msg     string
		swallow bool
	}{
		{"ssh: wait: remote command exited without exit status or exit signal", true},
		{"the guest closed the connection while running \"poweroff\"; the machine may have rebooted", true},
		{"the command did not finish in 2m0s (it was: apt-get install foo)", false},
		{"ssh vmuser@172.30.0.1:2222: unable to authenticate, no supported methods remain", false},
		{"ssh: dial tcp 172.30.0.1:2222: connect: no route to host", false},
	} {
		if got := channelDied(c.msg); got != c.swallow {
			t.Errorf("channelDied(%q) = %v, want %v", c.msg, got, c.swallow)
		}
	}
}

// THE DAEMON OWNS `-serial`, AND `Verbatim` MUST NOT DROP IT.
//
// `/api/state` promises that `<work>/console.log` holds the guest's serial output - it reports the
// byte count and the idle time, which is how a caller tells a boot in progress from a boot that
// stalled. A caller's vector naming only devices cannot remove the channel the daemon advertises.
//
// MEASURED: a leg whose vector had no `-serial` started qemu on the right machine, with KVM, booted
// the guest to OpenRC, and every wait on `console.log` read `(no console yet)` because nothing had
// opened the file.
func TestHasSerialDistinguishesTheConsoleFromTheAgentPort(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want bool
	}{
		{"no serial at all", []string{"-m", "768", "-kernel", "vmlinuz"}, false},
		{"the console is named", []string{"-serial", "file:console.log"}, true},
		// THE GUEST AGENT'S PORT IS NOT THIS CHANNEL. A vector with it and nothing else still gets the
		// daemon's `-serial`, because a QGA socket is not a console log.
		{"only the agent's port", []string{"-chardev", "socket,id=qga0,path=qga.sock",
			"-device", "isa-serial,chardev=qga0"}, false},
		{"both", []string{"-chardev", "socket,id=qga0,path=qga.sock",
			"-device", "isa-serial,chardev=qga0", "-serial", "file:mine.log"}, true},
	} {
		if got := hasSerial(c.args); got != c.want {
			t.Errorf("%s: hasSerial(%v) = %v, want %v", c.name, c.args, got, c.want)
		}
	}
}

// = THE ENCODER MUST SURVIVE THE SAMPLER'S NUMBERING, WHICH HAS HOLES =========================
//
// MEASURED (issue #15): staging every frame as its own ffmpeg process took 22.61 s for 200 frames and
// one process took 0.85 s - a 26.6x difference, and at 1 fps a long leg is ~10,000 frames. So the
// per-frame loop is gone and one ffmpeg reads a numbered sequence.
//
// THE NUMBERING IS THE PART THAT CAN GO WRONG SILENTLY. The sampler names frames by the CAPTURE
// sequence (`frame-17.png`, `frame-18.png`, `frame-40.png`) - the seq is global, so a capture that
// failed leaves a HOLE. `image2` STOPS AT THE FIRST GAP and encodes a one-frame video with no error,
// which is why this test uses names with holes: it is the case a naive `-start_number` fix fails.
func TestTheEncoderHandlesASparseFrameSequence(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg in this container")
	}
	dir := t.TempDir()

	// FOUR FRAMES, TWO SIZES, AND A HOLE IN THE NUMBERING - exactly what the sampler produces when a
	// capture misses and the guest changes mode.
	sizes := [][2]int{{1280, 800}, {1920, 1080}, {1920, 1080}, {1920, 1080}}
	var frames []string
	for i, wh := range sizes {
		seq := []int{17, 18, 40, 41}[i]
		p := filepath.Join(dir, fmt.Sprintf("frame-%d.png", seq))
		makeTestPNG(t, p, wh[0], wh[1])
		frames = append(frames, p)
	}

	r := &recording{path: filepath.Join(dir, "run.mp4"), width: 1920, height: 1080}
	r.encode(frames)
	if r.err != nil {
		t.Fatalf("encode failed on a sparse sequence: %v", r.err)
	}

	info, err := os.Stat(r.path)
	if err != nil {
		t.Fatalf("no video was written: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("the video is empty")
	}
	// AND THE FRAME COUNT IS THE INPUT'S, NOT ONE: a one-frame video is what the stop-at-the-gap bug
	// produces, and it would otherwise pass every check above.
	out, err := exec.Command("ffmpeg", "-hide_banner", "-i", r.path,
		"-map", "0:v:0", "-c", "copy", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg could not read the video back: %v (%s)", err, string(out))
	}
	if !strings.Contains(string(out), "frame=") {
		t.Fatalf("ffmpeg did not report frames while reading it back: %s", string(out))
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-count_frames",
		"-select_streams", "v:0", "-show_entries", "stream=nb_read_frames",
		"-of", "default=nw=1:nk=1", r.path).CombinedOutput()
	if err != nil {
		t.Skipf("no ffprobe to count frames with: %v", err)
	}
	if got := strings.TrimSpace(string(probe)); got != "4" {
		t.Fatalf("the video has %s frame(s), want 4 - a one-frame video is the stop-at-the-gap bug", got)
	}
}

// makeTestPNG writes a solid-colour PNG of the given size, using ffmpeg (already a dependency of the
// daemon) rather than pulling an image library into a daemon test.
func makeTestPNG(t *testing.T, path string, w, h int) {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=gray:s=%dx%d:d=1", w, h),
		"-frames:v", "1", path).CombinedOutput()
	if err != nil {
		t.Fatalf("could not write a test frame: %v (%s)", err, string(out))
	}
}
