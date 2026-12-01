package daemon

// THE TYPES A MACHINE'S DRIVER IMPLEMENTS, AND THEY LIVE HERE BECAUSE THE EXECUTOR IS GONE.
//
// = WHY THESE MOVED ===================================================================
//
// v0.0.5 deleted the walkthrough language: a walkthrough is a Python script that sends this daemon a
// qemu argv, clicks, keys, an `ssh` command and its credentials. That deleted the only CONSUMER of
// these interfaces - `internal/run`, the executor that turned `.walk` steps into calls - and with the
// consumer gone there is no reason to keep the interfaces in a package of their own, imported by a
// daemon that is their only implementation.
//
// SO `internal/run` AND `internal/walk` ARE DELETED, and the handful of types the daemon itself
// implements and uses are here. WHAT IS NOT CARRIED OVER is everything that existed for a step
// language: `Outcome`, `StepError`, the step dispatcher, the gate expressions, the OCR reader, the
// journal's step records. None of them has a caller in the Python path, which was measured rather
// than assumed: 50 hand-written legs call `vm.launch`, the client exposes no `create`, and no leg
// sends a `create` verb.
//
// THE SHAPES ARE UNCHANGED. `MachineDriver`, `Frame`, `Machine` and `BootSpec` are the same declarations
// `internal/run` had, because `*Driver` is their implementation and a changed method set would be a
// changed implementation. What is gone is the rest of that package.

import (
	"path/filepath"
	"time"

	"github.com/easydev-org/easyvm/internal/guest"
)

// MachineDriver is what the daemon's own machine implements.
//
// IT IS AN INTERFACE RATHER THAN THE CONCRETE `*Driver` SO A TEST CAN STAND IN FOR A MACHINE: several
// tests drive the daemon's command handler with a fake, and a fake needs something to implement.
type MachineDriver interface {
	// Frame captures the screen, for a caller that reads it or a failure that needs a picture.
	Frame() (Frame, error)
	// Click presses and releases at a point.
	Click(x, y int) error
	// DoubleClick presses twice with the gap that makes it a double-click.
	DoubleClick(x, y int) error
	// Key sends one qemu qcode.
	Key(qcode string) error
	// Stroke sends keys held together, for shift'd characters and ctrl combos.
	Stroke(modifiers []string, key string) error
	// Type types text at the current focus.
	Type(text string, perChar time.Duration) (unsupported []rune, err error)
	// Guest is the ssh connection, when a caller needs one.
	Guest() *guest.Client
	// Machine is the running instance, for a caller that starts or stops it.
	Machine() Machine
	// Log writes one line.
	Log(msg string)
}

// Frame is a captured screen.
type Frame interface {
	// Path is where the PNG is, for a post-mortem.
	Path() string
	// Size is the frame's own dimensions, never a constant.
	Size() (int, int)
	// Words are the text read from it, when a caller asked for text.
	Words() []string
}

// Machine is the part of a running guest a caller can change.
type Machine interface {
	// Boot starts the machine this description names.
	Boot(spec BootSpec) error
	// Stop shuts down by a NAMED method, or reports that it cannot.
	Stop(method string, grace time.Duration) error
	// Reboot resets and waits for it to come back.
	Reboot() error
	// IsRunning reports whether qemu is still there.
	IsRunning() bool
	// PressPowerButton asks the guest to shut down through ACPI, the way a physical power button
	// does. It SENDS NOTHING ELSE: the wait is the caller's.
	PressPowerButton() error
	// ResetMachine resets the machine through QMP - the same request the ACPI reset pin makes,
	// without needing a guest-side handler.
	ResetMachine() error
	// GuestAgent runs one `qemu-guest-agent` command and returns its output. The commands are the
	// protocol's own: ping, info, shutdown, exec, file-read, file-write, set-time, interfaces.
	GuestAgent(command string, args map[string]any) (string, error)
	// ReleaseDiff deletes the throwaway diff the machine ran on and proves the base it read
	// through was not written to. It is idempotent.
	ReleaseDiff() error
}

// BootSpec is the machine a caller describes in one call.
//
// `Verbatim` IS THE WHOLE POINT OF v0.0.5: the caller writes the qemu argv and this daemon adds only
// what it owns (`-qmp`, `-vnc`, and `-serial` when the vector has none). A caller that writes the
// whole vector gets exactly that vector, so a leg's qemu command is a leg's decision.
type BootSpec struct {
	// OS is windows, linux, macos, bsd or android.
	OS string
	// Disk is the target, and for a disk boot it is also what boots.
	Disk string
	// ISO is an installer medium. Windows, Linux and Android; macOS uses Recovery.
	ISO string
	// AnswerCD and DriverCD are the two extra media Windows Setup reads.
	AnswerCD string
	DriverCD string
	// Recovery is macOS's recovery image, attached as removable media.
	Recovery string
	// Incoming is a `snapshot:` file to restore from instead of booting.
	//
	// IT IS A SEPARATE FIELD FROM Disk BECAUSE THE TWO ANSWER DIFFERENT QUESTIONS. Disk says what
	// the guest's storage IS; Incoming says the guest's memory is already decided and qemu must load
	// it rather than run a boot loader. A resume without the disk finds nothing, and a disk boot with
	// an Incoming is a resume - so both must be given together, and Validate enforces it.
	Incoming string
	// FreshDisk says the target was CREATED BY THIS RUN, so nothing behind it needs protecting.
	//
	// SEPARATE FROM `Recovery` AND `ISO` ON PURPOSE - see `machine.Boot.FreshDisk` for the two defects
	// that conflating them produced. A `disk_gb:` step sets this; a `disk:` step that names a file
	// from somewhere does not.
	FreshDisk bool
	// Verbatim says Args is the WHOLE qemu argv rather than the devices a walk wrote.
	//
	// SEE `machine.Boot.Verbatim`: a `launch` from a Python caller sends the complete command line,
	// and the engine must not add a second `-machine` or `-display` to it.
	Verbatim bool
	// NoOverlay says the guest writes STRAIGHT TO THE DISK with no throwaway diff in front of it,
	// set by `overlay: false` on the file's `boot:` step.
	//
	// IT EXISTS FOR THE STAGES WHOSE DIFF DOES NOT FIT BESIDE THE DISK THEY START FROM: `publish`
	// reads the base AND the diff and writes a third file, so the peak is the sum of three. See
	// `machine.Boot.WantsOverlay` for the macOS measurement that added this.
	NoOverlay bool
	// OpenCoreROM, OpenCoreVars and BootImage are the macOS loader, built from the recovery image.
	//
	// THEY ARE DEAD FOR A `kind: folder` SHAPE, which names its own files in the shape rather than
	// three fields here. They stay for `kind: opencore`, the older spelling that a file may still
	// use, and FirmwareDir is the generic answer: the directory the firmware's files are in.
	OpenCoreROM  string
	OpenCoreVars string
	BootImage    string
	// FirmwareDir is the directory a `kind: folder` firmware's files are in.
	FirmwareDir string
	// Kernel and Initrd are the guest's kernel, for a microvm: there is no firmware to read a boot
	// sector, so the host supplies them.
	Kernel string
	Initrd string
	// MicroVM asks for the smallest machine that can boot a modern Linux kernel: NO FIRMWARE, no
	// emulated devices the guest does not need, and a direct kernel hand-off.
	//
	// IT EXISTS BECAUSE MOST OF WHAT THIS REPOSITORY DOES NEEDS A FULL MACHINE AND ALMOST NOTHING
	// ELSE DOES. A UEFI boot, a virtio disk, a VGA adapter and a USB tablet are all required to
	// drive a DISTRIBUTION INSTALLER through its GUI; a walkthrough that only has to prove "the
	// vocabulary drives a guest and the guest answers" pays for every one of them and needs none.
	// MEASURED on the kubuntu install: 4 GiB of RAM, 128 GiB of disk, and forty minutes, to run
	// thirty-eight steps.
	//
	// A MICROVM IS THE SAME ENGINE AND A SMALLER MACHINE, not a second path: the daemon still owns
	// one qemu, the dispatcher still reads the screen, and `see:`/`want:` still decide. Only the
	// qemu arguments differ.
	MicroVM bool
	// MicroVMDisplay is serial, terminal or desktop: whether a microvm gets a VGA adapter at all.
	MicroVMDisplay string
	// KernelAppend is the guest's OWN kernel command line.
	//
	// WITHOUT IT A MICROVM CAN ONLY RUN ALPINE'S DISKLESS NETBOOT. The engine always sent
	//
	//	console=ttyS0 modules=loop,squashfs,sd-mod modloop=/dev/vda
	//
	// MEASURED: a guest whose root is an EXT4 disk on /dev/vda mounted it, then had `modloop=/dev/vda`
	// mounted over it, then dropped to `initramfs emergency recovery shell launched` - and the walk
	// sat in "the console will say login" until its timeout. The default is right for one shape and
	// wrong for every other.
	KernelAppend string

	// Args ARE THE QEMU ARGUMENTS THIS FILE WROTE, IN ORDER, as `-flag value` pairs.
	//
	// THIS IS THE WHOLE OF WHAT THE ENGINE KNOWS ABOUT A MACHINE'S DEVICES NOW. There is no shape, no
	// firmware kind, no adapter type: the file that wants a VGA at 1920x1080 writes the argument, and
	// a machine this build has never heard of boots without a line of Go changing.
	//
	// THERE IS NO SUBSTITUTION. An argument is handed to qemu exactly as the file wrote it, because
	// qemu runs in the work directory and a path there is already the path qemu will open.
	Args []string
	// Machine is the `-machine` value, with the same placeholders.
	Machine string
	// Dir is the step's `dir:`.
	Dir string
}

// ConsolePath is where a machine's serial output is written.
//
// IT LIVES HERE RATHER THAN IN THE DELETED PACKAGE because `/api/state` promises this exact filename:
// it reports the file's byte count and how long it has been idle, which is how a caller tells a boot
// in progress from a boot that stalled. Two places that spell it differently is a promise that is
// true of one of them.
func ConsolePath(work string) string { return filepath.Join(work, "console.log") }
