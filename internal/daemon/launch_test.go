package daemon

import (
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
