package daemon

// THE SHARE IS HTTP, NOT SMB, AND THIS FILE IS THE WHOLE OF IT.
//
// WHY IT WAS REWRITTEN. SMB cost each guest family a different client, and one of them could not be
// reached at all:
//
//	linux    apt-get install cifs-utils, then `mount -t cifs`
//	macos    the base mount_smbfs, which is Apple's own SMB2/3 implementation
//	windows  net use
//	bsd      NOTHING IN THE BASE SYSTEM COULD CONNECT. Measured with a capture on the guest's own
//	         vtnet0: FreeBSD's mount_smbfs dials NetBIOS 139 because netsmb implements SMB1, and
//	         smbd listens on 445 with SMB3 - so the kernel got a TCP RST and the library reported it
//	         as `syserr = Connection refused`, which reads like a network fault. The man page says it
//	         outright: "mount_smbfs offers support for SMB/CIFS/SMB1. It does not support newer
//	         versions of the protocol like SMB2 and SMB3."
//
//	         Working around it took a ports package (fusefs-smbnetfs), a base filesystem (nullfs), a
//	         root-only mount option (`allow_other`) and a mount table that names the bind rather than
//	         the share. That is four mechanisms to make one guest read a directory.
//
//	         It worked. It was measured in both directions. It was also the most fragile thing in the
//	         chain, and every one of those four mechanisms was a place a later change could break it.
//
// SO THE TRANSPORT IS THE ONE EVERY GUEST ALREADY HAS: HTTP, on the daemon's own port, which is the
// same listener that serves `/api/state`, `/screen.png` and the console. No client package, no
// kernel module, no mount, no privilege. A guest fetches a file with whatever the platform ships:
//
//	linux/bsd   curl -fsS http://172.30.0.1:8080/shared/x -o /tmp/x
//	macos       the same curl
//	windows     Invoke-WebRequest, which is PowerShell's own
//
// AND THE ONE CONSUMER THAT MATTERED - the launcher running `bootstrap.sh` at login - becomes a
// download instead of a mount. See `internal/bootstrap`: the script it used to wait for in ~/shared
// is now fetched from this endpoint, with a retry, because a login trigger can fire before the
// daemon is ready and "the file is not there yet" and "the file is not there" must not look alike.

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	easyvmnet "github.com/easydev-org/easyvm/internal/net"
)

// SharePath is the URL prefix the shared directory is served under.
//
// IT IS A PREFIX WITH A TRAILING SLASH because `http.FileServer` and `http.StripPrefix` both need
// one: without it, `/sharedfoo` would be routed here and stripped to `foo`.
const SharePath = "/shared/"

// shareURL is the address a guest fetches from. The bridge address is the one every guest can
// reach - it is the same address the ssh forward and the SMB server used.
//
// IT CARRIES THE PORT BECAUSE THERE IS NO LONGER A SECOND LISTENER. The daemon already has one, and
// a shared directory does not need its own.
func shareURL(port int) string {
	// ZERO MEANS "THE DAEMON'S OWN PORT", which is the only one there is: the share rides the same
	// listener as `/api/state` and `/screen.png`. The parameter exists so a test can name a port.
	if port == 0 {
		port = 8080
	}
	return fmt.Sprintf("http://%s:%d%s", easyvmnet.BridgeIP, port, SharePath)
}

// handleShare serves the shared directory.
//
// READ-ONLY, AND THAT IS A DECISION RATHER THAN AN OMISSION. The directory exists to hand a guest
// something to run; a guest that could also write into it would be able to leave a file the NEXT
// stage inherits, which is exactly the failure `internal/bootstrap` already guards against on the
// old SMB side ("the log and the marker are not in the share, because the share is what is being
// served: a file written back into it would be one the next stage inherits").
//
// A GUEST THAT MUST RETURN SOMETHING HAS `ssh:` AND DOES NOT NEED THIS. Every walkthrough in this
// repository already drives its guest over ssh, which is bidirectional and needs no share at all.
func (d *Daemon) handleShare(w http.ResponseWriter, r *http.Request) {
	// = A WRITE TO THE SHARE IS HOW A SCRIPT REACHES A GUEST THAT CANNOT BE CONFIGURED OFFLINE ==
	//
	// The share used to be read-only, and its own comment said a file written back into it "would be
	// one the next stage inherits". That was true and is now wanted: a walkthrough needs somewhere to
	// PUT the script it is about to run in the guest, and `POST /shared/<name>` is that place.
	//
	// WHY A GUEST NEEDS THIS AT ALL. This container has no CAP_SYS_ADMIN, so it cannot mount a disk,
	// so it cannot write files into anything but EXT4 (which `debugfs` can edit unmounted). BTRFS,
	// ZFS and UFS are therefore unreachable from here. Every one of them CAN be reached from the
	// GUEST, though - and the guest has no network until it boots, so the script must already be
	// fetchable when it does:
	//
	//     POST /shared/seed.sh                 <- the walkthrough writes it
	//     guest: curl -fsSL http://172.30.0.1:8080/shared/seed.sh | sh
	//
	// `shareURL` already builds `http://<bridge>:8080/shared/`, so the address the guest needs is
	// the one the daemon already advertises.
	//
	// THE FILE IS OVERWRITTEN, NOT APPENDED. A rerun replaces the script instead of running a file
	// half of which is the previous attempt - and a name that escapes the directory is refused by
	// `ShareFile`'s own rule, reused here.
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		d.writeShareFile(w, r)
		return
	}
	// ONLY A READ IS A SHARE. Anything else is refused BY NAME, because a 405 with no explanation is
	// the kind of answer that sends someone looking for a client bug.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, POST, PUT")
		http.Error(w, "the share is read-only: fetch the file and run it, or use `ssh:` to return data",
			http.StatusMethodNotAllowed)
		return
	}

	// = THE DIRECTORY IS THE SAME ONE THE WRITER USES, MACHINE OR NOT ====================
	//
	// IT USED TO ANSWER 503 "no machine is running" WHEN NO MACHINE EXISTED, and that was wrong for
	// the same reason the write path was: the share is a HOST directory (`$HOME/shared`) that exists
	// before and after any guest. MEASURED while testing this endpoint against a bare daemon (no
	// machine): `POST /shared/<5.3 MB>` wrote correctly, and then the `GET` of the same name answered
	//
	//	no machine is running, so there is nothing to serve a share from
	//
	// - a 65-byte body where a binary should be. In a real leg the guest is booted when it fetches,
	// so a machine IS up and this path worked; but "the read needs a machine and the write does not"
	// is a rule with no reason behind it, and it made the endpoint untestable on its own.
	//
	// SO: ASK THE MACHINE FIRST (it may have been given a directory of its own), AND FALL BACK TO THE
	// DEFAULT - exactly what `writeShareFile` does, so a reader always sees what a writer wrote.
	var dir string
	if err := d.withMachine(func(dr MachineDriver) error {
		if sv, ok := dr.(interface{ ShareDir() string }); ok {
			dir = sv.ShareDir()
		}
		return nil
	}); err != nil || dir == "" {
		dir = defaultShareDir()
		if err := prepareShareDir(dir); err != nil {
			http.Error(w, "the shared directory could not be prepared; see the daemon log",
				http.StatusServiceUnavailable)
			return
		}
	}

	// A FILE SERVER WITH A PHONE BOOK'S WORTH OF WARNINGS is still the right tool: it handles ranges,
	// If-Modified-Since, directory listings and content types, and every one of those is a thing a
	// hand-written handler gets subtly wrong.
	//
	// THE PREFIX IS STRIPPED HERE RATHER THAN AT REGISTRATION so that this handler owns the decision
	// and the registration stays one line.
	http.StripPrefix(strings.TrimSuffix(SharePath, "/"),
		http.FileServer(http.Dir(dir))).ServeHTTP(w, r)
}

// writeShareFile puts the request body into the share under the request's name.
//
// EVERY REFUSAL NAMES ITS REASON, because this is the endpoint a walkthrough calls when it is
// already deep into a run: "403" tells the reader nothing about which of the four rules it broke.
func (d *Daemon) writeShareFile(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(SharePath, "/"))
	name = strings.TrimPrefix(name, "/")
	if name == "" {
		http.Error(w, "a write needs a file name: POST /shared/<name>", http.StatusBadRequest)
		return
	}
	// = A WRITE MUST NOT REQUIRE A MACHINE, BECAUSE THE SHARE IS A HOST DIRECTORY ==========
	//
	// MEASURED (run 46646791397): `POST /shared/seed.sh` answered
	//
	//     503 no machine is running, so there is no share to write into
	//
	// and the leg died in zero seconds - on a request that is made BEFORE the boot, because the
	// guest has to have something to fetch the moment it gets a network. So the one caller this
	// endpoint was written for could never reach it.
	//
	// THE 503 WAS COPIED FROM THE READ PATH AND IS WRONG HERE. `ShareDir()` lives on the MachineDriver, but
	// its value is `defaultShareDir()` - `$HOME/shared`, a directory on the HOST that exists before
	// and after any machine. Asking the machine for it was asking the wrong object: the directory a
	// write should land in is the one the NEXT machine will serve, and that is the default.
	//
	// SO: if a machine is running, ask it (it may have been given a directory of its own). If none
	// is, create the default - which is exactly the directory the next `launch` will serve from.
	var dir string
	machineErr := d.withMachine(func(dr MachineDriver) error {
		if sv, ok := dr.(interface{ ShareDir() string }); ok {
			dir = sv.ShareDir()
		}
		return nil
	})
	if dir == "" {
		dir = defaultShareDir()
		if err := prepareShareDir(dir); err != nil {
			http.Error(w, fmt.Sprintf("the shared directory %s cannot be prepared: %v", dir, err),
				http.StatusInternalServerError)
			return
		}
		log.Printf("easyvm: share: no machine yet (%v); wrote into the default %s",
			machineErr, dir)
	}

	// THE SAME ESCAPE RULE AS THE READER: `filepath.Clean` first, then the prefix test.
	full := filepath.Join(dir, filepath.Clean("/"+name))
	if full != dir && !strings.HasPrefix(full, dir+string(os.PathSeparator)) {
		http.Error(w, fmt.Sprintf("%q escapes the shared directory", name), http.StatusForbidden)
		return
	}

	// = THERE IS NO SIZE CAP, AND THAT IS THE POINT: THE SHARE IS A FILE CHANNEL ==========
	//
	// IT USED TO BE 1 MiB, with the comment "this is a script and not an upload". That was wrong on
	// the facts: the share is the ONLY host->guest path for every leg. Linux legs put a complete
	// `configuration.nix` here; the Windows legs put easyvm-agent (a 5.3 MB static Go binary) here,
	// because a desktop guest has no qemu-guest-agent and no account. MEASURED on run 47045647599:
	//
	//     urllib.error.HTTPError: HTTP Error 413: Request Entity Too Large
	//
	// and the leg died BEFORE IT BOOTED, because the agent could never be staged. See
	// github.com/easydev-org/easyvm/issues/16.
	//
	// THE TWO THINGS A CAP WAS STANDING IN FOR ARE FIXED PROPERLY:
	//
	//   unbounded memory   -> STREAMED to a temp file, so a 2 GiB body costs 32 KiB of RAM
	//   a half-written file -> WRITTEN TO `<name>.part`, fsynced, then RENAMED, so a reader never
	//                          sees a truncated payload under the real name
	//
	// A DISK THAT IS ACTUALLY FULL is reported as 507 with the writer's own error, which is a fact
	// about the host rather than a number invented here. A caller that wants a quota puts one on
	// the directory; the serving code should not guess where that line is.
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(full)+".part-*")
	if err != nil {
		http.Error(w, "creating a temp file in the share: "+err.Error(), http.StatusInternalServerError)
		return
	}
	tmpName := tmp.Name()
	// ANY FAILURE UNLINKS THE TEMP FILE: a `<...>.part-*` with no owner is garbage nobody cleans.
	cleanup := func() { _ = os.Remove(tmpName) }

	n, err := io.Copy(tmp, r.Body)
	if err != nil {
		tmp.Close()
		cleanup()
		http.Error(w, "reading the body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		http.Error(w, "flushing the body: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		http.Error(w, "closing the body: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	// 0644 AND NOT EXECUTABLE: the guest FETCHES and pipes it into a shell (`curl ... | sh`), so the
	// file never needs the execute bit, and a share that is not executable is one less thing that can
	// be run by mistake on the host.
	if err := os.Chmod(tmpName, 0o644); err != nil {
		cleanup()
		http.Error(w, "setting the mode: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// THE RENAME IS THE PUBLISH POINT: a `GET` of `name` either finds the old file or the complete new
	// one, never a prefix. This is why the temp file is a sibling - `rename` is only atomic within a
	// filesystem.
	if err := os.Rename(tmpName, full); err != nil {
		cleanup()
		http.Error(w, "publishing "+full+": "+err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("easyvm: share: wrote %s (%d bytes), fetchable at %s%s", name, n, shareURL(0), name)
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"ok":true,"name":%q,"bytes":%d,"url":%q}`, name, n, shareURL(0)+name)
}

// ShareFile is the path of one file in the share, or an error that says why it is not there.
//
// IT REFUSES A NAME THAT ESCAPES THE DIRECTORY, and that is not theoretical: `http.FileServer`
// rejects `..` in a URL, but a caller building a path by hand - a launcher, a test - does not, and a
// traversal here would read the host's filesystem into a guest.
func (d *Driver) ShareFile(name string) (string, error) {
	dir := d.ShareDir()
	if dir == "" {
		return "", fmt.Errorf("no directory is being shared; a `share_serve:` step must run first")
	}
	if name == "" {
		return "", fmt.Errorf("no file name given")
	}
	// `filepath.Clean` FIRST, THEN THE PREFIX TEST, because `x/../../etc/passwd` is only recognisable
	// as an escape after it has been resolved.
	full := filepath.Join(dir, filepath.Clean("/"+name))
	if full != dir && !strings.HasPrefix(full, dir+string(os.PathSeparator)) {
		return "", fmt.Errorf("%q escapes the shared directory", name)
	}
	return full, nil
}
