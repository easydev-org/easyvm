// Package net creates the bridge, the tap, DHCP, NAT and the port forwards a guest is reached on.
//
// THERE IS ONE NETWORK MODE AND IT IS THIS ONE.
//
// qemu can also do `-netdev user`, which needs no privileges, no tap and no helper. It is not
// available here, and the reason is not preference:
//
//	THE HOST'S smbd LISTENS ON THE BRIDGE ADDRESS. A guest mounts ~/shared over SMB, the server is
//	host-side (see internal/share), and it binds 172.30.0.1. A user-mode guest lives on 10.0.2.0/24
//	and cannot route to 172.30.0.1, so every `share_mount:` step would fail with a network error
//	that reads as a broken share.
//
//	qemu's own `-netdev user,smb=<dir>` was the other route and it was removed: it makes qemu fork
//	its own smbd, which is a second server with a second config, and the Python implementation
//	spent several runs discovering which of the two was refusing a macOS client.
//
// SO A CONTAINER NEEDS /dev/net/tun AND NET_ADMIN, AND IT IS TOLD SO BEFORE ANYTHING IS CREATED.
// The Python implementation found out at `ip link add`, where the error is
//
//	RTNETLINK answers: Operation not permitted
//
// which reads as a broken network rather than a missing capability. `Preflight` below answers the
// question first, and separates the three failures because they have three different fixes.
package net

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Network is the fixed addressing every guest uses.
//
// THE ADDRESSES ARE FIXED, NOT ALLOCATED. One guest per container means there is nothing to
// coordinate, and a fixed pair is what makes a log line like `ssh 172.30.0.2` readable without
// looking anything up. dnsmasq hands the guest its address by MAC.
const (
	BridgeName = "qemubr0"
	TapName    = "qemutap0"
	BridgeIP   = "172.30.0.1"
	GuestIP    = "172.30.0.2"
	Prefix     = 24
	// TapMAC is the MAC the tap presents and the one dnsmasq leases GuestIP to.
	TapMAC = "52:54:00:56:4d:01"
	// MTU IS READ FROM THE INTERFACE THIS CONTAINER'S TRAFFIC ACTUALLY LEAVES THROUGH, and the
	// constant is only the fallback.
	//
	// THE GUEST'S MTU HAS TO FIT INSIDE THE CONTAINER'S. Kubernetes and its CNI take fifty bytes for
	// encapsulation, so a container's eth0 is 1450 while a guest told 1500 sends packets that are
	// dropped silently on a link the container cannot see. NOTHING REPORTS IT: no ICMP comes back,
	// the TCP handshake completes because those segments are small, and so does the TLS ClientHello -
	// and then the server's Certificate is several kilobytes, does not fit, and never arrives. TLS
	// never finishes and the pane waits for an answer that cannot come.
	//
	// MEASURED, FROM THE REFERENCE IMPLEMENTATION: macOS 15 sat on the Setup Assistant's Screen Time
	// pane for eight minutes with three ESTABLISHED connections to an Apple CDN whose byte counter
	// did not move once. Two CI runs were blamed on "an unreachable Apple host" before this was found:
	//
	//	ping -M do -s 1422 17.157.64.66   (packet 1450)  OK
	//	ping -M do -s 1472 17.157.64.66   (packet 1500)  DROPPED
	//
	// THE HARD-CODED 1450 WAS RIGHT FOR THIS CLUSTER AND WRONG AS A RULE. A node whose uplink is
	// smaller, or a run behind a tunnel, gets the same silent stall and no way to see why.
	MTU = 1450

	// mtuOverrideEnv lets a host whose uplink differs from what the container reports say so.
	mtuOverrideEnv = "VM_MTU"
)

// UplinkMTU is the MTU of the interface this container's traffic leaves through.
//
// IT IS READ FROM THE KERNEL RATHER THAN ASSUMED, and the fallback is the constant above because a
// container with no default route has no link to fit inside. The order is: the override, then the
// interface of the default route, then the first non-loopback interface, then 1450.
func UplinkMTU() int {
	if v := os.Getenv(mtuOverrideEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	// THE DEFAULT ROUTE'S INTERFACE IS THE HONEST ANSWER, because that is where the packets go.
	if out, err := run("ip", "route", "show", "default"); err == nil {
		for _, field := range strings.Fields(out) {
			if mtu, ok := mtuOf(field); ok {
				return mtu
			}
		}
	}
	// AND WITHOUT A DEFAULT ROUTE, ANY REAL INTERFACE BEATS A GUESS.
	if entries, err := os.ReadDir("/sys/class/net"); err == nil {
		for _, e := range entries {
			if e.Name() == "lo" || strings.HasPrefix(e.Name(), "qemutap") {
				continue
			}
			if mtu, ok := mtuOf(e.Name()); ok {
				return mtu
			}
		}
	}
	return MTU
}

// mtuOf reads one interface's MTU, reporting false for a name that is not an interface.
func mtuOf(name string) (int, bool) {
	b, err := os.ReadFile("/sys/class/net/" + name + "/mtu")
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ErrNoTun and ErrNoNetAdmin are the two capability failures, separate because the fixes differ.
var (
	// ErrNoTun means /dev/net/tun is absent or unopenable: the container was started without
	// `--device /dev/net/tun`.
	ErrNoTun = errors.New("/dev/net/tun is not usable")
	// ErrNoNetAdmin means a bridge cannot be created: the container needs `--cap-add NET_ADMIN`.
	ErrNoNetAdmin = errors.New("a bridge cannot be created")
)

// Preflight answers "can this environment run a guest at all" before anything is created.
//
// IT IS THREE CHECKS AND THEY ARE NOT THE SAME QUESTION:
//
//  1. does /dev/net/tun exist      -> the device was not mounted   -> --device /dev/net/tun
//  2. can it be opened             -> mounted, but no permission    -> --device /dev/net/tun
//  3. can a bridge be created      -> NET_ADMIN is missing          -> --cap-add NET_ADMIN
//
// Reading CapEff would answer 3 too and would be wrong: it reports the capability set, not whether
// the kernel allows the operation in this namespace. Creating and deleting a bridge is the only
// honest test, and it costs a millisecond.
func Preflight() error {
	f, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%w: the file does not exist, so the container was started without "+
			"`--device /dev/net/tun`. Without it no guest can be reached on the bridge, and qemu's "+
			"user-mode networking cannot replace it because the host's smbd listens on %s",
			ErrNoTun, BridgeIP)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%w: the file exists but cannot be opened, so the container needs "+
			"`--device /dev/net/tun`", ErrNoTun)
	case err != nil:
		return fmt.Errorf("%w: %v", ErrNoTun, err)
	}
	f.Close()

	// A BRIDGE NAMED FOR THIS CHECK, so a concurrent run cannot be disturbed by it.
	probe := "qemuprobe0"
	if out, err := run("ip", "link", "add", "dev", probe, "type", "bridge"); err != nil {
		return fmt.Errorf("%w: `ip link add type bridge` failed: %v (%s). The container needs "+
			"`--cap-add NET_ADMIN`", ErrNoNetAdmin, err, firstLine(out))
	}
	// THE PROBE IS DELETED AND ITS FAILURE IS NOT FATAL: leaving it would make the next run's
	// preflight fail for a reason that is this run's fault.
	_, _ = run("ip", "link", "del", "dev", probe)
	return nil
}

// Up creates the bridge, the tap, DHCP, NAT and the port forwards.
//
// IT IS IDEMPOTENT, because a daemon may be asked to run more than one walkthrough and a second
// `ip link add` on an existing device is an error that would look like a failure.
func Up(sshPort int, forwards []int) error {
	if err := Preflight(); err != nil {
		return err
	}

	// A LEFTOVER TAP FROM A DAEMON THAT WAS KILLED IS THE FAILURE, NOT A DETAIL.
	//
	// MEASURED IN THE LAB POD, TWICE: a walk interrupted with SIGTERM left `qemutap0` attached and
	// `DOWN`, and THE NEXT RUN COULD NOT START AT ALL - qemu is asked to open a tap that already
	// exists, exits immediately, and says nothing of its own, so `daemon.log` ends at
	// `booting linux from the installer` and the failure looks like a broken ISO.
	//
	// `Down()` cannot be relied on for this: a process killed between `exec.Command` and its cleanup
	// never reaches it. So the TAP IS REMOVED HERE, BEFORE IT IS CREATED, which makes every boot
	// self-healing rather than dependent on the last one having ended politely.
	//
	// THE BRIDGE IS LEFT ALONE ON PURPOSE: it is idempotent to re-add (`ip link add` on an existing
	// bridge fails harmlessly and the address/routes below are set fresh), while deleting it would
	// drop the container's own route for the length of the rebuild.
	_, _ = run("ip", "link", "set", TapName, "down")
	if out, err := run("ip", "link", "del", "dev", TapName); err == nil {
		fmt.Printf("  network: removed a leftover %s from a previous run\n", TapName)
		_ = out
	}

	// FORWARDING FIRST, BECAUSE EVERY RULE BELOW ASSUMES IT - AND IT IS READ BEFORE IT IS WRITTEN.
	//
	// `ip_forward` IS PER NETWORK NAMESPACE. If this process is in a namespace that already
	// forwards - the host's, which is what a CI job container usually gets - there is nothing to
	// set, and attempting the write is what produced, three runs in a row,
	//
	//	boot the disk: boot: net.ipv4.ip_forward: exit status 1
	//
	// a message that named neither the setting's current value nor the reason. /proc/sys is
	// mounted read-only in most containers, so a write fails even where the value is already
	// right; reading first is the difference between "this must be changed" and "this is fine".
	//
	// THE PYTHON IMPLEMENTATION NEVER FOUND THIS because lib/net.py runs
	// `sysctl -w net.ipv4.ip_forward=1` through `_sh()`, whose `check` defaults to False - the
	// return code is discarded. It was never failing; it was never asking.
	if err := ensureIPForward(); err != nil {
		return err
	}

	// THE BRIDGE. `ip link add` fails if it exists, which is the normal case on a second run.
	if out, err := run("ip", "link", "add", "dev", BridgeName, "type", "bridge"); err != nil {
		if !alreadyExists(out) {
			return fmt.Errorf("creating %s: %v (%s)", BridgeName, err, firstLine(out))
		}
	}
	for _, step := range [][]string{
		{"address", "add", fmt.Sprintf("%s/%d", BridgeIP, Prefix), "dev", BridgeName},
		{"link", "set", BridgeName, "mtu", strconv.Itoa(UplinkMTU())},
		{"link", "set", BridgeName, "up"},
	} {
		// EACH IS ALLOWED TO SAY "already there": `address add` on an interface that has it, and
		// `link set` on one already up, both exit non-zero on some kernels.
		if out, err := run("ip", step...); err != nil && !alreadyExists(out) {
			return fmt.Errorf("ip %s: %v (%s)", strings.Join(step, " "), err, firstLine(out))
		}
	}
	// IPv6 IS DISABLED PER INTERFACE rather than globally, so the container's own stack is not
	// changed for a guest that never asked.
	_, _ = run("sysctl", "-w", "net.ipv6.conf."+BridgeName+".disable_ipv6=1")

	// THE TAP. `user` is what lets qemu open it as an unprivileged owner of the device, which is
	// why the container does not need to run qemu as root.
	if out, err := run("ip", "tuntap", "add", "dev", TapName, "mode", "tap", "user",
		strconv.Itoa(os.Getuid())); err != nil && !alreadyExists(out) {
		return fmt.Errorf("ip tuntap add: %v (%s)", err, firstLine(out))
	}
	for _, step := range [][]string{
		{"link", "set", TapName, "mtu", strconv.Itoa(UplinkMTU())},
		{"link", "set", "dev", TapName, "up", "promisc", "on"},
		{"link", "set", "dev", TapName, "master", BridgeName},
	} {
		if out, err := run("ip", step...); err != nil {
			return fmt.Errorf("ip %s: %v (%s)", strings.Join(step, " "), err, firstLine(out))
		}
	}
	_, _ = run("sysctl", "-w", "net.ipv6.conf."+TapName+".disable_ipv6=1")

	// A PERMANENT ARP ENTRY FOR THE GUEST, BECAUSE DYNAMIC ARP FLAPS ON THIS RUNNER.
	//
	// MEASURED on run 45828251788, whose four host-diag shots read, at four different seconds while
	// the guest was up and listening on 0.0.0.0:22:
	//
	//	ip neigh: 172.30.0.2 ... DELAY       <- arp was mid-probe
	//	ip neigh: 172.30.0.2 ... REACHABLE
	//	ip neigh: 172.30.0.2 ... DELAY
	//	ip neigh: 172.30.0.2 ... REACHABLE
	//
	// and every probe - even after the engine was changed to dial the guest's own 22, no DNAT - was
	// `dial tcp 172.30.0.2:22: connect: no route to host`. `no route to host` is EHOSTUNREACH, which
	// on a directly-connected /24 means ARP failed AT THE MOMENT OF THE SEND: the neighbour entry
	// had flipped to a state that required a fresh resolution, the SYN went out before the reply came
	// back, and the kernel returned host-unreachable rather than waiting. A guest that answers ARP
	// only sometimes is enough to make every probe fail while `ping` a second later says 0% loss.
	//
	// KEEP THE BRIDGE'S FRAMES OUT OF IPTABLES ENTIRELY, BECAUSE DOCKER'S RULES CANNOT BE SEEN FROM
	// INSIDE THE CONTAINER.
	//
	// MEASURED: on CI (`--cap-add NET_ADMIN`, NOT `--privileged`) every host->guest SYN to
	// 172.30.0.2:22 is `i/o timeout`, conntrack for it is empty, ARP is REACHABLE, the guest's sshd
	// listens on 0.0.0.0:22, its firewall is off, FORWARD accepts 172.30.0.2 and the MASQUERADE rule
	// excludes the guest subnet - and `ping 172.30.0.1` from the guest is 0% loss. The SAME image,
	// SAME disk, in the lab pod dials 172.30.0.2:22 and reads `SSH-2.0-OpenSSH_10.6`. The pod is not
	// Docker; CI is.
	//
	// When `net.bridge.bridge-nf-call-iptables=1` (the host default, inherited into the container)
	// every frame crossing qemubr0 is handed to the iptables tables - including the HOST's Docker
	// chains, which live outside this container's netns and are invisible to `iptables -S` here. A
	// bridge frame that Docker's host-side rules drop is gone before this container's own FORWARD
	// ACCEPT or MASQUERADE exclusions ever matter, which is exactly why every rule looks right and
	// the packet still never arrives.
	//
	// Turning it off makes the bridge a plain L2 switch for this guest: frames are forwarded by the
	// bridge itself, and this container's own iptables still governs what leaves via eth0 to the
	// internet. It is the closest a NET_ADMIN container can get to the pod's behaviour. A failure is
	// ignored on purpose - some kernels mount /proc/sys/net/bridge read-only in a container, and on
	// those the previous layers (FORWARD insert, MASQUERADE exclusion) are still in force.
	// OPT-IN, LIKE THE STATIC ARP: fork does NOT touch bridge-nf-call and passes ssh on the same
	// desktops, so changing a kernel-global netfilter behaviour by default is a candidate for the bug
	// rather than a fix. `EASYVM_BRIDGE_NF0=1` enables it if a host genuinely needs it.
	if os.Getenv("EASYVM_BRIDGE_NF0") == "1" {
		_, _ = run("sysctl", "-w", "net.bridge.bridge-nf-call-iptables=0")
		_, _ = run("sysctl", "-w", "net.bridge.bridge-nf-call-ip6tables=0")
	}

	// THE MAC IS FIXED AND KNOWN (TapMAC, leased to GuestIP by dnsmasq), so there is nothing to
	// discover. A permanent neighbour entry removes the resolution entirely: the host already knows
	// the MAC, and no SYN can race a probe it does not need to do. This is the same reason the guest
	// side is not touched - the guest is correct in every frame; it is the HOST's belief about where
	// the guest is that flickers.
	// THE STATIC ARP ENTRY IS OFF BY DEFAULT, BECAUSE IT MAY BE THE BUG.
	//
	// fork (which PASSES ssh on endeavour/manjaro/zorin/mx/nixos - easyvm-fork has linux-*-ssh tags
	// from 2026-11-19/20) has NO static ARP: it lets the guest answer ARP normally. This entry was
	// added here to stop a DELAY<->REACHABLE flap, and after it every host->guest SYN reaches the
	// tap with the right destination MAC (52:54:00:56:4d:01, per the -e capture) and the guest STILL
	// does not answer, with nstat InHdrErrors/InAddrErrors/ListenDrops all zero - a frame the guest's
	// IP stack never counted, i.e. dropped at the virtio layer. A pinned neighbour whose MAC is not
	// the one the guest's virtio device actually uses would deliver every frame to a MAC the guest
	// discards in hardware, and it would look exactly like this.
	//
	// `EASYVM_STATIC_ARP=1` re-enables it for a host that genuinely needs it. Default is dynamic
	// ARP, which is what the passing fork runs.
	if os.Getenv("EASYVM_STATIC_ARP") == "1" {
		_, _ = run("ip", "neigh", "replace", GuestIP, "lladdr", TapMAC, "dev", BridgeName, "nud", "permanent")
	}

	if err := startDHCP(); err != nil {
		return err
	}
	// THE GUEST'S RESOLVER, WHICH IS ALSO THE NAME TABLE THE EGRESS RULES READ.
	//
	// DNS IS NOT JUST DNS HERE. The proxy and the udp relay see addresses (`142.250.1.1:443`), and a
	// rule for `.youtube.com` can only match if somebody watched the query that produced that address
	// and remembered it. This resolver is that somebody: it forwards the query upstream, records the
	// A/AAAA answers with the query's own TTL, and answers the guest. Until it ran, `block: .ads.com`
	// was a rule that could never match anything - a fact found by trying it (see dns.go).
	//
	// IT GOES AFTER startDHCP BECAUSE dnsmasq MUST HAVE RELEASED PORT 53 FIRST. Both bind the bridge
	// address, and two sockets cannot hold one address. dnsmasq now runs with `port=0` (DHCP only),
	// so this bind succeeds; before that change it would have failed with EADDRINUSE.
	StopDNS()
	if server, err := StartDNS(ResolverUpstreams()); err != nil {
		// BEST EFFORT, LIKE THE UDP RELAY, AND FOR THE SAME REASON: a guest that can reach the
		// internet by address is more useful than no network at all. But it is LOGGED, because the
		// consequence - every egress rule that names a domain silently matching nothing - is exactly
		// the kind of failure that otherwise shows up as "the rule did not work".
		//
		// AND THAT LOGGED LINE IS NOT ENOUGH, WHICH IS WHAT THE SANDBOX MEASURED. See the SUCCESS
		// branch below.
		logf("dns: %v (name rules will not match; a guest can still resolve through dnsmasq)", err)
	} else {
		dnsServer = server
		// = A RESOLVER THE GUEST CANNOT USE IS WORSE THAN NO RESOLVER ===================
		//
		// MEASURED in the sandbox pod, on the real `linux-ubuntu` disk: the guest's `apt-get update`
		// printed nothing for minutes and never finished. The cause was three facts that only make
		// sense together:
		//
		//   1. `applyDNSRedirect` installs `-A EASYVM_DNS -p udp --dport 53 -j DNAT
		//      --to-destination 172.30.0.1:53`, so EVERY query the guest makes is redirected to this
		//      resolver - it cannot fall back to another one;
		//   2. nothing was listening on 172.30.0.1:53 (`ss -lnu | grep :53` printed nothing), so every
		//      query was silently dropped;
		//   3. and `UPSTREAMS` were `172.18.0.10`, which DOES answer (tested with a hand-built UDP
		//      query: 342 bytes back).
		//
		// So the redirect pointed at a closed port. Whether StartDNS failed here or a later
		// `Up`/`Down` cycle stopped it, the state the guest sees is "DNS is a black hole".
		//
		// THIS LINE MAKES THE NEXT RUN SAY WHICH, because the previous one said nothing at all: the
		// failure branch is `logf`, the success branch was silent, and the log therefore could not
		// distinguish "started fine" from "the call was never reached".
		logf("dns: listening on %s:53 with %d upstream(s)", BridgeIP, len(ResolverUpstreams()))
	}
	if err := applyNAT(); err != nil {
		return err
	}
	// THE GUEST'S DNS GOES TO THE RESOLVER ABOVE, WHETHER OR NOT THE GUEST CO-OPERATES.
	//
	// The DHCP lease asks the guest to use the bridge, and a guest that does needs nothing more. This
	// catches the one that does not: an installer with 8.8.8.8 compiled in, a restored resolver
	// config, a `dig @1.1.1.1`. Those queries would otherwise leave through MASQUERADE and be
	// answered without this daemon seeing the name - so a rule for that domain would silently match
	// nothing. `dnsServer != nil` is the degraded case: no resolver means no redirect, because
	// sending queries to a closed port is worse than letting them out un-recorded.
	if err := applyDNSRedirect(fmt.Sprintf("%s/%d", BridgeIP, Prefix), dnsServer != nil); err != nil {
		return err
	}
	if err := applyForwards(sshPort, forwards); err != nil {
		return err
	}
	// THE GUEST'S UDP, WHICH TCP RULES CANNOT CARRY.
	//
	// A SOCKS5 PROXY FORWARDS UDP OVER ITS OWN ASSOCIATION, not over CONNECT, so `iptables` cannot
	// put the guest's datagrams through one: they have to reach a tun device the daemon owns, and the
	// daemon then speaks SOCKS5 UDP ASSOCIATE on the guest's behalf. See `udprelay.go`.
	//
	// IT IS BEST-EFFORT, AND THAT IS DELIBERATE: a guest whose UDP cannot be relayed should still boot
	// with a working TCP egress rather than fail `Up` and have no network at all. The failure is
	// printed once, here, because the alternative is a QUIC timeout inside the guest with no
	// explanation anywhere.
	//
	// THE PREVIOUS RELAY GOES FIRST: `Up` can run twice on a daemon that was restarted without its
	// namespace being rebuilt, and a second tun device with the first one's route still installed
	// would answer for traffic the first is also reading.
	StopUDPRelay()
	if relay, err := StartUDPRelay(GuestIP); err != nil {
		// THROUGH logf, NOT fmt.Printf: see SetLogf. This is the line that was invisible in a
		// container's daemon log, where a stage could not see why its guest's UDP was timing out.
		logf("udp relay: %v (the guest's UDP will not be proxied)", err)
	} else if relay != nil {
		udpRelay = relay
	}
	return nil
}

// ipForwardPath is the kernel's own answer to "is forwarding on", per namespace.
const ipForwardPath = "/proc/sys/net/ipv4/ip_forward"

// ensureIPForward turns on IPv4 forwarding, or explains why it could not.
//
// IT READS FIRST. A namespace that already forwards needs nothing, and the write would fail
// anyway in a container whose /proc/sys is read-only - which is most of them, including GitHub
// Actions' job containers. So "already 1" is success, not a skipped check.
func ensureIPForward() error {
	if cur, err := os.ReadFile(ipForwardPath); err == nil {
		if strings.TrimSpace(string(cur)) == "1" {
			return nil
		}
	}

	// NOT ALREADY ON, SO IT HAS TO BE WRITTEN. `sysctl -w` is used rather than writing /proc
	// directly because it also applies the change if the kernel accepts it through its own
	// interface, and it fails with a sentence when it does not.
	out, err := run("sysctl", "-w", "net.ipv4.ip_forward=1")
	if err != nil {
		now, readErr := os.ReadFile(ipForwardPath)
		state := "unreadable"
		if readErr == nil {
			state = strings.TrimSpace(string(now))
		}
		return fmt.Errorf("net.ipv4.ip_forward is %s and could not be set: %v (%s). Forwarding "+
			"is what lets the guest reach anything outside its tap - without it a DHCP lease "+
			"arrives and every later connection times out. In a container this is /proc/sys/net "+
			"being read-only, not a missing capability: the namespace has to be created with "+
			"`--sysctl net.ipv4.ip_forward=1`, or be the host's", state, err, firstLine(out))
	}
	return nil
}

// Down removes what Up created, and is safe on a partially-created network.
func Down() {
	// THE RESOLVER BEFORE THE DHCP SERVER. dnsmasq runs with `port=0` now, so the order does not
	// matter for the port - but the reverse order would be wrong the moment that changed back, and
	// a stale listener on the bridge's 53 would make the next `Up` fail with EADDRINUSE.
	StopDNS()
	dnsServer = nil

	// THE RELAY OWNS A TUN DEVICE AND A ROUTE, so it is torn down before the rules that point into
	// it - a route whose device is gone is a route `ip route flush` has to be told about separately.
	StopUDPRelay()
	udpRelay = nil

	spec := fmt.Sprintf("%s/%d", BridgeIP, Prefix)

	// THE JUMPS GO BEFORE THE CHAIN, OR THE CHAIN CANNOT GO.
	//
	// `iptables -X <chain>` REFUSES a chain that is still referenced, so flushing and deleting it
	// first leaves the jump in PREROUTING pointing at a chain that no longer exists - which fails
	// silently here and accumulates a dangling rule per run. The Python implementation has the
	// same three lines in the same order for the same reason.
	//
	// BOTH JUMPS, because both are added by applyForwards: PREROUTING for a connection from
	// outside the container, OUTPUT for one of this container's own processes.
	for _, where := range [][]string{
		{"PREROUTING", "-d", spec},
		{"OUTPUT", "-d", spec, "-p", "tcp"},
	} {
		// A JUMP THAT IS NOT THERE IS NOT A FAILURE, and `-D` says so with exit 1.
		for {
			if _, err := run("iptables", append([]string{"-t", "nat", "-D"}, append(where,
				"-j", forwardChain)...)...); err != nil {
				break
			}
		}
	}
	_, _ = run("iptables", "-t", "nat", "-F", forwardChain)
	_, _ = run("iptables", "-t", "nat", "-X", forwardChain)

	// THE TRANSPARENT PROXY GOES WITH IT: jump, chain, listener, in that order. A listener left
	// running would keep a port open for a bridge that no longer exists, and a chain left referenced
	// makes the next `-N` fail with "already exists" for a chain nobody can see.
	StopTransparentProxy()
	for _, chain := range []string{"PREROUTING", "OUTPUT"} {
		for {
			if _, err := run("iptables", "-t", "nat", "-D", chain, "-s", spec,
				"-j", proxyChain); err != nil {
				break
			}
		}
	}
	// THE OUTPUT JUMP HAS A DIFFERENT SHAPE - it negates the destination - so it is removed by its
	// own exact match rather than by the loop above, which would silently miss it and leave a rule
	// pointing at a chain that is about to be deleted.
	for {
		if _, err := run("iptables", "-t", "nat", "-D", "OUTPUT", "-p", "tcp",
			"!", "-d", spec, "-j", proxyChain); err != nil {
			break
		}
	}
	_, _ = run("iptables", "-t", "nat", "-F", proxyChain)
	_, _ = run("iptables", "-t", "nat", "-X", proxyChain)

	// AND THE DNS REDIRECT, whose chain lives in PREROUTING as its own jump. It goes here rather than
	// beside StopDNS at the top because it is an iptables rule like the two above, and Down() removes
	// the rules in one block so a reader can see every one that Up added.
	removeDNSRedirect(spec)

	_, _ = run("iptables", "-F", "FORWARD")
	_, _ = run("iptables", "-t", "nat", "-D", "POSTROUTING", "-s", spec, "-j", "MASQUERADE")
	stopDHCP()
	// THE TAP AND THE BRIDGE HAVE TO GO, AND A FAILED DELETE IS NOT SILENT.
	//
	// MEASURED IN THE LAB POD: a daemon killed while a walk was running left `qemutap0` attached to
	// `qemubr0`, and THE NEXT RUN COULD NOT START AT ALL - qemu exits immediately when asked to open
	// a tap that already exists, with no message of its own, so the log ends at `booting linux` and
	// reads like a boot failure.
	//
	// The delete used to be `_, _ = run(...)`: correct while it succeeds, and invisible when it does
	// not. These calls cannot fail for a reason the caller can act on, so they stay non-fatal - but
	// they now SAY so, because the failure they cause is three steps away and looks like something
	// else entirely.
	for _, name := range []string{TapName, BridgeName} {
		if out, err := run("ip", "link", "del", "dev", name); err != nil {
			// A DEVICE THAT WAS NEVER CREATED IS NOT A LEFTOVER. `ip link del` answers "Cannot find
			// device" with exit 1, which is the normal case for a run that failed before `Up`.
			if !strings.Contains(string(out), "Cannot find device") {
				fmt.Printf("  network: could not remove %s: %v (%s)\n", name, err, strings.TrimSpace(string(out)))
			}
		}
	}
}

// --- helpers ---------------------------------------------------------------------------

func run(name string, args ...string) (string, error) {
	out, err := runOne(name, args...)
	// IPTABLES IS WRITTEN TO BOTH BACKENDS, BECAUSE DOCKER MAY USE THE OTHER ONE.
	//
	// On a modern kernel there are two `iptables` front-ends: the LEGACY one (xtables) and the NFT
	// one, and their tables are SEPARATE - a rule in legacy is invisible to nft and vice versa.
	// Docker programs iptables-NFT. If the `iptables` on PATH here is the legacy binary, every
	// ACCEPT this engine writes lands in a table the kernel never consults for the bridge traffic,
	// and the guest is unreachable through rules that `iptables -S` here shows as present.
	//
	// MEASURED context: on CI (`--cap-add NET_ADMIN`, Docker) the guest listens on 0.0.0.0:22, its
	// firewall is off, ARP/route are right, and `dial tcp 172.30.0.2:22` is `i/o timeout` with empty
	// conntrack - while the SAME image and disk in the non-Docker lab pod reads SSH-2.0-OpenSSH_10.6.
	// Writing the WRITE operations to both binaries removes the "wrong table" possibility outright,
	// so the next run either passes or the diagnosis (iptables --version, which tables exist) says
	// plainly that it is not this.
	//
	// ONLY WRITES ARE MIRRORED. `-S`, `-L`, `-C` and `-t ... -S` are reads or checks; running a check
	// against the other backend would change its answer and confuse the callers' idempotency logic.
	if name == "iptables" && isIPTablesWrite(args) {
		for _, alt := range []string{"iptables-nft", "iptables-legacy"} {
			if alt == "iptables" {
				continue
			}
			// A backend that does not exist exits with "executable file not found"; ignore it.
			_, _ = runOne(alt, args...)
		}
	}
	return out, err
}

// isIPTablesWrite reports whether an iptables arg list changes a table (as opposed to reading it).
func isIPTablesWrite(args []string) bool {
	for _, a := range args {
		switch a {
		case "-A", "--append", "-I", "--insert", "-D", "--delete", "-N", "--new-chain",
			"-F", "--flush", "-X", "--delete-chain", "-P", "--policy":
			return true
		}
	}
	return false
}

func runOne(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// alreadyExists reports whether a creation failed because the thing was already there.
//
// IT TAKES THE COMMAND'S OUTPUT, NOT ITS ERROR, AND THAT WAS A REAL BUG. `ip` and `iptables` both
// exit 2 for every kind of failure and put the reason on stderr, so the error value is always
// exactly `exit status 2` - it never contains "File exists". This function was written against
// `err.Error()`, which means it ALWAYS RETURNED FALSE and every "idempotent" call in this package
// was not: a second `Up` would fail on the existing bridge, and the log would say
// `creating br-easyvm: exit status 2`, naming neither the device nor the reason.
//
// The message is still the only way to tell the cases apart - exit 2 is all `ip` says otherwise -
// so the text is what is matched, from the place the text actually is.
func alreadyExists(output string) bool {
	// `Address already assigned` IS THE ONE A SECOND RUN HITS AND THE ONE THAT WAS MISSING.
	//
	// `ip addr add` on a bridge that already carries the address fails with
	// `Error: ipv4: Address already assigned.` - a different sentence from the `File exists` the
	// bridge creation produces - so a run after a failed one refused to start with
	//
	//	boot the disk: boot: ip address add 172.30.0.1/24 dev qemubr0:
	//	exit status 2 (Error: ipv4: Address already assigned.)
	//
	// Measured here: the guest had already been configured by the previous attempt, and the retry
	// could not get past its own leftovers. Idempotence is the whole point of the check.
	for _, needle := range []string{
		"File exists", "already exists", "RTNETLINK answers: File exists",
		"Address already assigned", "Cannot assign requested address",
	} {
		if strings.Contains(output, needle) {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
}

// WaitForPort waits until something accepts TCP on the guest's address.
//
// THIS IS NOT "IS SSHD UP". A listening socket means the bridge, the tap, the DHCP lease and the
// DNAT rule all work; whether the daemon authenticates is a different question, and keeping them
// apart is what lets a log say "no route to host" (no lease), "connection refused" (lease, no
// listener) and "timed out" (lease, packets unanswered) - three faults that read identically if
// collapsed into one.
func WaitForPort(host string, port int, timeout, poll time.Duration,
	onWait func(elapsed time.Duration, last error)) error {
	if poll <= 0 {
		poll = 2 * time.Second
	}
	start := time.Now()
	deadline := start.Add(timeout)
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var last error
	for {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err == nil {
			conn.Close()
			return nil
		}
		last = err
		if time.Now().After(deadline) {
			return fmt.Errorf("nothing accepted TCP on %s within %s: %w", addr, timeout, last)
		}
		if onWait != nil {
			onWait(time.Since(start), last)
		}
		time.Sleep(poll)
	}
}
