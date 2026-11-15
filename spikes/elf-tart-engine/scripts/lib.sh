# lib.sh — shared helpers for the elf-tart-engine spike scripts.
#
# Source it; do not run it. Everything here is stock `tart`, the installed
# plasticturtle firewall shim, and plain `ssh`. No plasticturtle subcommand
# drives a VM. Delete this directory and nothing else notices.
#
# Knobs (environment):
#   SPIKE_IMAGE   image to clone        (default: Golden Gate base)
#   SPIKE_STATE   persistent scratch    (default: ~/.local/state/elf-tart-spike)
#                 holds the spike's ssh key, known_hosts, and per-VM policy/logs
#   SPIKE_SHIM_DIR dir holding the shim named "softnet"
#                 (default: ~/.local/state/plasticturtle/firewall)
#   SPIKE_SUBNET  sandbox /24 handed to the shim (default: 192.168.252.0/24)
#   SPIKE_ALLOW   space-separated domain allowlist for the restricted policy
#   SPIKE_POLICY_FILE  use this policy file as-is instead of writing one
#
# Every VM this library creates is named elfspike-<something>, so a cleanup
# can find exactly the spike's clones: `tart list | grep elfspike-`.

: "${SPIKE_IMAGE:=ghcr.io/cirruslabs/macos-golden-gate-base:latest}"
SPIKE_BASE_IMAGE=ghcr.io/cirruslabs/macos-golden-gate-base:latest
SPIKE_XCODE_IMAGE=ghcr.io/cirruslabs/macos-golden-gate-xcode:27.2
# tart clone otherwise evicts least-recently-used OCI cache entries (the golden
# images themselves) to make room. Never let it.
export TART_NO_AUTO_PRUNE=1
: "${SPIKE_STATE:=$HOME/.local/state/elf-tart-spike}"
: "${SPIKE_SHIM_DIR:=$HOME/.local/state/plasticturtle/firewall}"
: "${SPIKE_SUBNET:=192.168.252.0/24}"
: "${SPIKE_ALLOW:=}"
SPIKE_USER=admin
SPIKE_PASSWORD=admin

mkdir -p "$SPIKE_STATE"
chmod 700 "$SPIKE_STATE"

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
die() { log "FATAL: $*"; exit 1; }

# now: wall clock in seconds with millisecond precision.
now() { perl -MTime::HiRes=time -e 'printf "%.3f\n", time'; }
# since T0: seconds elapsed since T0 (from now), to 0.1 s.
since() { awk -v a="$1" -v b="$(now)" 'BEGIN{printf "%.1f\n", b-a}'; }

vmdir() { echo "$SPIKE_STATE/vm/$1"; }

# data_free_kb: free KiB on the volume holding ~/.tart (APFS clones share
# blocks, so a clone's real cost is the drop in free space, not du).
data_free_kb() { df -k "$HOME/.tart" | awk 'NR==2{print $4}'; }

# vm_clone NAME [IMAGE] — tart clone the image into NAME.
vm_clone() {
	local name=$1 image=${2:-$SPIKE_IMAGE}
	case $name in elfspike-*) ;; *) die "vm name must start with elfspike-: $name" ;; esac
	tart clone "$image" "$name"
	mkdir -p "$(vmdir "$name")"
}

# spike_images_check — fail unless both golden images are still in tart's cache.
spike_images_check() {
	local i
	for i in "$SPIKE_BASE_IMAGE" "$SPIKE_XCODE_IMAGE"; do
		tart list --source oci --format json | jq -e --arg n "$i" 'any(.[]; .Name == $n)' >/dev/null ||
			die "golden image missing from tart cache: $i"
	done
}

# vm_policy NAME — write the shim's restricted policy for NAME and print its path.
vm_policy() {
	local d p allow="" a
	d=$(vmdir "$1")
	p=$d/netfw-policy.json
	mkdir -p "$d"
	for a in $SPIKE_ALLOW; do allow="$allow${allow:+, }\"$a\""; done
	if [ -n "$allow" ]; then
		printf '{\n  "policy": "restricted",\n  "allow": [%s]\n}\n' "$allow" >"$p"
	else
		printf '{\n  "policy": "restricted"\n}\n' >"$p"
	fi
	chmod 600 "$p"
	echo "$p"
}

# vm_shim_log NAME — the shim's log for NAME (DENY lines, stats, shutdown).
vm_shim_log() { echo "$(vmdir "$1")/softnet-shim.log"; }

# vm_start NAME — `tart run --no-graphics --net-softnet` detached, with the
# shim's environment exactly as internal/supervisor/netfw.go shimEnv builds it.
# No terminal is attached: stdin is /dev/null and output goes to a log.
# The shim log is created here, as the user: the shim's first line is written
# while it is still root, and a log it creates is root-owned 0600 (unreadable
# without sudo). Appending to an existing file keeps the user's ownership.
vm_start() {
	local name=$1 d policy
	d=$(vmdir "$name")
	[ -x "$SPIKE_SHIM_DIR/softnet" ] || die "shim not installed at $SPIKE_SHIM_DIR/softnet"
	policy=${SPIKE_POLICY_FILE:-$(vm_policy "$name")}
	mkdir -p "$d"
	(umask 077; touch "$d/softnet-shim.log")
	PATH="$SPIKE_SHIM_DIR:$PATH" \
		PT_NETFW_POLICY="$policy" \
		PT_SHIM_LOG="$d/softnet-shim.log" \
		PT_NETFW_SUBNET="$SPIKE_SUBNET" \
		nohup tart run --no-graphics --net-softnet "$name" \
		</dev/null >>"$d/tart-run.log" 2>&1 &
	echo $! >"$d/tart-run.pid"
	disown 2>/dev/null || true
}

# vm_running NAME — true while tart reports NAME running.
vm_running() { tart list --source local --format json | jq -e --arg n "$1" 'any(.[]; .Name == $n and .Running)' >/dev/null; }

# vm_ip NAME — the guest's address, or nothing.
vm_ip() { tart ip "$1" 2>/dev/null; }
# vm_ip_cached NAME — VM_IP when vm_wait_ssh last found it for NAME, else vm_ip.
vm_ip_cached() { if [ "${VM_IP_NAME:-}" = "$1" ] && [ -n "${VM_IP:-}" ]; then echo "$VM_IP"; else vm_ip "$1"; fi; }

# ssh options: the spike's own key and known_hosts, nothing from ~/.ssh/config.
spike_ssh_opts() {
	printf '%s\n' -F /dev/null \
		-o UserKnownHostsFile="$SPIKE_STATE/known_hosts" \
		-o StrictHostKeyChecking=no -o LogLevel=ERROR \
		-o ConnectTimeout=5 -o ServerAliveInterval=5 -o ServerAliveCountMax=3
}

spike_key() {
	[ -f "$SPIKE_STATE/id_ed25519" ] ||
		ssh-keygen -q -t ed25519 -N '' -C elf-tart-spike -f "$SPIKE_STATE/id_ed25519"
	echo "$SPIKE_STATE/id_ed25519"
}

# vm_wait_ssh NAME [TIMEOUT_S] — poll until sshd accepts a TCP connection and
# answers with its banner. Prints progress every 10 s. Sets VM_IP, remembered
# for NAME only (VM_IP_NAME), so ssh to another VM still asks tart for its IP.
vm_wait_ssh() {
	local name=$1 timeout=${2:-300} t0 last=0 el banner
	t0=$(now)
	VM_IP= VM_IP_NAME=$name
	while :; do
		el=$(since "$t0")
		[ "${el%.*}" -ge "$timeout" ] && { log "$name: no sshd after ${timeout}s"; return 1; }
		[ -z "$VM_IP" ] && VM_IP=$(vm_ip "$name")
		if [ -n "$VM_IP" ]; then
			banner=$(nc -G 2 -w 2 "$VM_IP" 22 </dev/null 2>/dev/null | head -1)
			case $banner in SSH-*) log "$name: sshd up at $VM_IP after ${el}s ($banner)"; return 0 ;; esac
		fi
		if [ $((${el%.*} - last)) -ge 10 ]; then
			last=${el%.*}
			log "$name: waiting for sshd (${el}s, ip=${VM_IP:-none})"
		fi
		sleep 1
	done
}

# vm_authorize NAME — install the spike's public key in the guest, logging in
# once with the image's password through SSH_ASKPASS (plain ssh, no sshpass).
vm_authorize() {
	local name=$1 ip key askpass
	ip=$(vm_ip_cached "$name")
	key=$(spike_key)
	if vm_ssh "$name" true 2>/dev/null; then return 0; fi
	askpass=$SPIKE_STATE/askpass.sh
	printf '#!/bin/sh\necho %s\n' "$SPIKE_PASSWORD" >"$askpass"
	chmod 700 "$askpass"
	# shellcheck disable=SC2046
	SSH_ASKPASS="$askpass" SSH_ASKPASS_REQUIRE=force DISPLAY=none \
		ssh $(spike_ssh_opts) -o PubkeyAuthentication=no \
		-o PreferredAuthentications=password,keyboard-interactive -T \
		"$SPIKE_USER@$ip" \
		'umask 077; mkdir -p ~/.ssh; cat >>~/.ssh/authorized_keys' <"$key.pub"
	vm_ssh "$name" true
}

# vm_ssh NAME [ssh-args...] -- COMMAND — plain `ssh -T` (no PTY) to the guest
# with the spike key. Extra ssh options may precede the command.
vm_ssh() {
	local name=$1 ip
	shift
	ip=$(vm_ip_cached "$name")
	[ -n "$ip" ] || die "$name: no IP"
	# shellcheck disable=SC2046
	ssh $(spike_ssh_opts) -o BatchMode=yes -o IdentitiesOnly=yes \
		-i "$(spike_key)" -T -l "$SPIKE_USER" "$ip" "$@"
}

# vm_shutdown NAME [TIMEOUT_S] — graceful stop: the guest shuts itself down
# (`sudo shutdown -h now` over ssh) and we wait for `tart run` to exit. Falls
# back to vm_stop if the guest has not powered off by the timeout.
vm_shutdown() {
	local name=$1 timeout=${2:-120} pid t0
	pid=$(cat "$(vmdir "$name")/tart-run.pid" 2>/dev/null)
	vm_ssh "$name" 'sudo -n shutdown -h now' >/dev/null 2>&1 || true
	t0=$(now)
	while [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; do
		[ "$(since "$t0" | cut -d. -f1)" -ge "$timeout" ] && { log "$name: guest shutdown timed out"; vm_stop "$name" 0; return 1; }
		sleep 0.2
	done
	VM_IP=
}

# vm_stop NAME [TIMEOUT_S] — `tart stop`, then wait for tart run to exit.
# NOTE: in tart 2.41.1 `tart stop` SIGINTs `tart run`, which cancels the VM
# task and calls VZVirtualMachine.stop() — an immediate power-off, not a guest
# shutdown. Use vm_shutdown when the disk must be left clean.
vm_stop() {
	local name=$1 timeout=${2:-60} pid
	tart stop --timeout "$timeout" "$name" || true
	pid=$(cat "$(vmdir "$name")/tart-run.pid" 2>/dev/null)
	while [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; do sleep 0.2; done
	VM_IP=
}

# vm_delete NAME — delete a spike clone (refuses anything not elfspike-*).
vm_delete() {
	case $1 in elfspike-*) ;; *) die "refusing to delete non-spike vm: $1" ;; esac
	vm_running "$1" && vm_stop "$1" 10
	tart delete "$1"
	rm -rf "$(vmdir "$1")"
}

# vm_push_repo NAME SRC_REPO DEST — send every ref of SRC_REPO into the guest
# as a git bundle on ssh stdin, and fetch it into DEST (cloned on first use).
vm_push_repo() {
	local name=$1 src=$2 dest=$3
	git -C "$src" bundle create - --all 2>/dev/null |
		vm_ssh "$name" "set -e; cat >/tmp/elfspike-in.bundle
			if [ -d '$dest/.git' ]; then git -C '$dest' fetch -q /tmp/elfspike-in.bundle '+refs/heads/*:refs/remotes/host/*'
			else git clone -q /tmp/elfspike-in.bundle '$dest'; git -C '$dest' fetch -q /tmp/elfspike-in.bundle '+refs/heads/*:refs/remotes/host/*'; fi
			rm -f /tmp/elfspike-in.bundle"
}

# vm_seed_repo NAME SRC_REPO DEST — the git channel inward. Every branch of
# SRC_REPO goes in as one bundle on ssh stdin, written to a file in the guest
# and fetched into DEST. DEST ends with SRC's branches, SRC's current branch
# checked out, no remote at all, and each seeded tip recorded under
# refs/elf/seed/* (what vm_collect_repo leaves out). Re-seeding an existing
# DEST only moves refs/elf/seed/*; the guest's own branches are left alone.
vm_seed_repo() {
	local name=$1 src=$2 dest=$3 head
	head=$(git -C "$src" symbolic-ref --short HEAD)
	git -C "$src" bundle create - --branches 2>/dev/null |
		vm_ssh "$name" "set -e; f=/tmp/elfspike-seed.\$\$.bundle; cat >\"\$f\"
			if [ -d '$dest/.git' ]; then
				git -C '$dest' fetch -q \"\$f\" '+refs/heads/*:refs/elf/seed/*'
			else
				git init -q '$dest'
				git -C '$dest' fetch -q --update-head-ok \"\$f\" '+refs/heads/*:refs/heads/*' '+refs/heads/*:refs/elf/seed/*'
				git -C '$dest' checkout -q '$head'
			fi
			rm -f \"\$f\""
}

# vm_collect_repo NAME DEST SRC_REPO OUT — the git channel outward. The guest
# writes `git bundle create -` of every branch commit it has beyond the seeded
# tips to ssh stdout; the host saves it to OUT, runs `git bundle verify` in
# SRC_REPO (which holds the prerequisites), and fetches the branches into
# refs/guest/NAME/*. Fails, leaving no OUT, when the guest has nothing new.
vm_collect_repo() {
	local name=$1 dest=$2 src=$3 out=$4
	if ! vm_ssh "$name" "git -C '$dest' bundle create -q - --branches --not --glob='refs/elf/seed/*'" >"$out.part"; then
		rm -f "$out.part"
		return 1
	fi
	mv "$out.part" "$out"
	git -C "$src" bundle verify -q "$out" >/dev/null &&
		git -C "$src" fetch -q "$out" "+refs/heads/*:refs/guest/$name/*"
}

# spike_cleanup — stop and delete every elfspike-* clone. For trap use.
spike_cleanup() {
	local n
	for n in $(tart list --source local --format json | jq -r '.[].Name | select(startswith("elfspike-"))'); do
		log "cleanup: $n"
		vm_delete "$n"
	done
}
