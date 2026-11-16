package supervisor

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/kenkeiter/plasticturtle/internal/config"
	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/netfw"
	"github.com/kenkeiter/plasticturtle/internal/progname"
)

// restricted reports whether this instance runs under the domain firewall.
func (r *run) restricted() bool {
	return r.p.Config != nil && r.p.Config.Network.Policy == config.NetRestricted
}

// networkRunOpts returns the tart run additions for the network policy: for an
// open policy, the zero values (unchanged behavior); for a restricted policy,
// --net-softnet plus the environment that shadows softnet with the firewall
// shim, names the written policy file, and pins the sandbox subnet.
//
// It fails the boot if the shim is not correctly installed. That is deliberate:
// a restricted policy that silently fell back to open networking would be a
// firewall that is not there, which is worse than not booting.
func (r *run) networkRunOpts() (softnet bool, env []string, err error) {
	if !r.restricted() {
		return false, nil, nil
	}
	shim := r.d.Store.ShimPath()
	if err := verifyShim(shim, os.Stat); err != nil {
		return false, nil, coded(headless.CodeFirewallUnavailable, fmt.Errorf("restricted network policy needs the firewall shim: %w\n"+
			"install it once with: "+progname.Get()+" setup", err))
	}
	ifaces, err := readHostIfaces()
	if err != nil {
		return false, nil, fmt.Errorf("network: cannot enumerate host interfaces to pick a sandbox subnet: %w", err)
	}
	subnet, err := chooseSandboxSubnet(ifaces)
	if err != nil {
		return false, nil, err
	}
	policyPath, err := r.writePolicyFile()
	if err != nil {
		return false, nil, err
	}

	env = shimEnv(
		filepath.Dir(shim),
		policyPath,
		filepath.Join(r.d.Store.ProjectDir(r.p.ProjectID), "softnet-shim.log"),
		subnet,
	)
	r.logf("network: restricted; %d allowed domains; subnet %s; shim %s",
		len(r.p.Config.Network.Allow), subnet, shim)
	return true, env, nil
}

// shimEnv is the environment tart is launched with under a restricted policy,
// and through tart the shim it spawns. It is a pure function so the contract
// with the shim can be asserted without an installed setuid binary.
func shimEnv(shimDir, policyPath, logPath string, subnet netip.Prefix) []string {
	return []string{
		// Shim dir first so tart resolves our "softnet"; the rest of PATH stays
		// so tart itself resolves.
		"PATH=" + shimDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"PT_NETFW_POLICY=" + policyPath,
		"PT_SHIM_LOG=" + logPath,
		// The shim creates the vmnet interface itself and needs the subnet
		// explicitly: macOS hands raw vmnet clients a hardcoded 192.168.2.0/24
		// otherwise, and ignores com.apple.vmnet.plist.
		"PT_NETFW_SUBNET=" + subnet.String(),
	}
}

// writePolicyFile renders the resolved allowlist as the shim's policy document
// and writes it into the instance directory, returning its path.
func (r *run) writePolicyFile() (string, error) {
	doc := &netfw.PolicyDoc{
		Policy: string(config.NetRestricted),
		Allow:  r.p.Config.Network.Allow,
	}
	raw, err := doc.Marshal()
	if err != nil {
		return "", fmt.Errorf("network: marshal policy: %w", err)
	}
	path := filepath.Join(r.d.Store.ProjectDir(r.p.ProjectID), "netfw-policy.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", fmt.Errorf("network: write policy: %w", err)
	}
	return path, nil
}

// VerifyShim checks that the installed firewall shim is safe for tart to run
// setuid. It is exported so `plasticturtle setup` fails setup the same way a boot
// would, from one definition of "correctly installed".
func VerifyShim(path string) error { return verifyShim(path, os.Stat) }

// verifyShim checks that path is a firewall shim safe for tart to run setuid:
// a regular file owned by root, with the setuid bit set, and not writable by
// group or other. Any failure is actionable by reinstalling the shim.
func verifyShim(path string, stat func(string) (os.FileInfo, error)) error {
	fi, err := stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("shim not installed at %s", path)
		}
		return fmt.Errorf("stat shim %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("shim %s is not a regular file", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("shim %s: cannot read ownership", path)
	}
	if st.Uid != 0 {
		return fmt.Errorf("shim %s is not owned by root (uid %d); re-run setup", path, st.Uid)
	}
	if fi.Mode()&os.ModeSetuid == 0 {
		return fmt.Errorf("shim %s is missing its setuid bit; re-run setup", path)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("shim %s is group/world writable (%#o); re-run setup", path, fi.Mode().Perm())
	}
	return nil
}

// hostIface is a host network interface reduced to what collision detection
// needs. It is separated from net.Interface so the detector is unit-testable.
type hostIface struct {
	name     string
	prefixes []netip.Prefix
	isVMNet  bool // a vmnet bridge (bridge*), which legitimately shares the subnet
}

// Sandbox subnet candidates: 192.168.<high>.0/24 down to 192.168.<low>.0/24.
// The high end of 192.168/16 is scanned downward because consumer routers hand
// out the low end (0, 1, 2, 100…), so the first candidates are the least likely
// to be taken.
const (
	sandboxSubnetHigh = 252
	sandboxSubnetLow  = 200
)

// chooseSandboxSubnet returns the highest free /24 in the candidate range for
// the sandbox network. pt must pick the subnet itself and hand it to the shim:
// macOS gives raw vmnet clients a hardcoded 192.168.2.0/24 — a range in common
// use on home and office LANs — and ignores com.apple.vmnet.plist, but it does
// honor an explicitly requested subnet.
//
// A candidate is free only if it overlaps no host interface network at all.
// vmnet bridges are included here, unlike in detectSubnetCollision: a bridge
// already on a candidate belongs to another running VM, whose network we would
// otherwise duplicate.
func chooseSandboxSubnet(ifaces []hostIface) (netip.Prefix, error) {
	for third := sandboxSubnetHigh; third >= sandboxSubnetLow; third-- {
		cand := netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 168, byte(third), 0}), 24)
		if !overlapsAnyIface(cand, ifaces) {
			return cand, nil
		}
	}
	return netip.Prefix{}, fmt.Errorf(
		"network: no free subnet for the sandbox: host interfaces occupy every candidate "+
			"from 192.168.%d.0/24 to 192.168.%d.0/24.\n"+
			"Disconnect a VPN or virtual network that spans this range and retry",
		sandboxSubnetHigh, sandboxSubnetLow)
}

// overlapsAnyIface reports whether the candidate shares address space with any
// IPv4 network configured on the host.
func overlapsAnyIface(cand netip.Prefix, ifaces []hostIface) bool {
	for _, ifc := range ifaces {
		for _, p := range ifc.prefixes {
			if !p.Addr().Is4() {
				continue
			}
			if prefixesOverlap(cand, p) {
				return true
			}
		}
	}
	return false
}

// prefixesOverlap reports whether two networks share any address, in either
// direction of containment (a /16 host route swallows a /24 sandbox).
func prefixesOverlap(a, b netip.Prefix) bool {
	return a.Contains(b.Masked().Addr()) || b.Contains(a.Masked().Addr())
}

// checkVMNetCollision aborts the boot if the guest's subnet collides with a real
// host network. pt pins the sandbox subnet before boot, so this is a backstop:
// it catches a subnet that was not applied as asked, or an interface (a VPN, a
// docking station) that appeared between the choice and the boot. When the two
// networks share a range, the host's bridge steals addresses (a gateway, a DNS
// server) from the real network and host connectivity breaks. Detecting it lets
// pt tear down — restoring the host — with a clear message, rather than leaving
// the user with mysteriously broken networking.
func (r *run) checkVMNetCollision() error {
	if !r.restricted() || r.vmIP == "" {
		return nil
	}
	guest, err := netip.ParseAddr(r.vmIP)
	if err != nil {
		return nil // not fatal; if we cannot parse it we cannot judge it
	}
	ifaces, err := readHostIfaces()
	if err != nil {
		r.logf("network: could not enumerate host interfaces for collision check: %v", err)
		return nil
	}
	if detail, collides := detectSubnetCollision(guest, ifaces); collides {
		return fmt.Errorf("network: the sandbox subnet collides with a host network (%s).\n"+
			"This breaks host connectivity. pt picks an unused subnet before boot, so either the\n"+
			"pinned subnet was not applied or this interface appeared mid-boot; retry, and if it\n"+
			"persists check for a VPN or virtual network covering 192.168.%d.0–192.168.%d.0",
			detail, sandboxSubnetLow, sandboxSubnetHigh)
	}
	return nil
}

// detectSubnetCollision reports whether guest's /24 overlaps the network of any
// non-vmnet host interface. The guest address itself lives on a vmnet bridge, so
// bridge interfaces are excluded; a hit on any other interface means the two
// networks share address space.
func detectSubnetCollision(guest netip.Addr, ifaces []hostIface) (string, bool) {
	guest24 := netip.PrefixFrom(guest, 24).Masked()
	for _, ifc := range ifaces {
		if ifc.isVMNet {
			continue
		}
		for _, p := range ifc.prefixes {
			if !p.Addr().Is4() {
				continue
			}
			if prefixesOverlap(guest24, p) {
				return fmt.Sprintf("%s on interface %s overlaps sandbox %s", p, ifc.name, guest24), true
			}
		}
	}
	return "", false
}

// readHostIfaces snapshots the host's interfaces for collision detection.
func readHostIfaces() ([]hostIface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []hostIface
	for _, ifc := range ifs {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		h := hostIface{
			name:    ifc.Name,
			isVMNet: strings.HasPrefix(ifc.Name, "bridge"),
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if p, ok := netipPrefixFromIPNet(ipn); ok {
					h.prefixes = append(h.prefixes, p)
				}
			}
		}
		out = append(out, h)
	}
	return out, nil
}

func netipPrefixFromIPNet(n *net.IPNet) (netip.Prefix, bool) {
	addr, ok := netip.AddrFromSlice(n.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	ones, _ := n.Mask.Size()
	return netip.PrefixFrom(addr.Unmap(), ones), true
}
