#!/bin/bash
# s7-two-vms.sh — S7: a trunk VM and an owner VM at once; a third refused;
# switching the owner (stop one owner clone, start another) timed to sshd.
#
# Three clones of the base image, each behind its own shim on its own /24:
#   elfspike-trunk   192.168.252.0/24   long-lived, never stopped mid-run
#   elfspike-owner-a 192.168.251.0/24
#   elfspike-owner-b 192.168.250.0/24   booted once beforehand, so it is an
#                                       "existing clone" when switched to
# Usage: s7-two-vms.sh   (creates and deletes all three)
set -uo pipefail
. "$(dirname "$0")/lib.sh"

T=elfspike-trunk A=elfspike-owner-a B=elfspike-owner-b
net() { case $1 in $T) echo 192.168.252.0/24 ;; $A) echo 192.168.251.0/24 ;; $B) echo 192.168.250.0/24 ;; esac; }
r() { echo "RESULT $*"; }
W=$(mktemp -d "${TMPDIR:-/tmp}/s7.XXXXXX")
trap 'for n in $T $A $B; do vm_delete "$n" 2>/dev/null; done; rm -rf "$W"' EXIT

start() { SPIKE_SUBNET=$(net "$1") vm_start "$1"; }
up() { vm_wait_ssh "$1" 300 && vm_authorize "$1"; }
running() { tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")'; }
host_mem() { vm_stat | awk '/page size/{ps=$8} /Pages free/{f=$3} /Pages active/{a=$3} /Pages wired/{w=$4} END{printf "free=%dMiB active=%dMiB wired=%dMiB", f*ps/1048576, a*ps/1048576, w*ps/1048576}'; }
boot_marker() { vm_ssh "$1" 'sysctl -n kern.boottime | sed "s/^{ sec = \([0-9]*\),.*/\1/"'; }

for n in $T $A $B; do vm_clone "$n"; done
spike_images_check
r macs="$(for n in $T $A $B; do printf '%s=%s ' "$n" "$(tart get "$n" --format json | jq -r '.MACAddress // .macAddress // empty')"; done)"
r host_before="$(host_mem) cpus=$(sysctl -n hw.ncpu) mem=$(($(sysctl -n hw.memsize) / 1073741824))GiB"

# owner-b's first boot, alone: afterwards it is an existing, stopped clone.
start $B
up $B || die "$B: first boot"
vm_ssh $B 'echo owner-b >~/owner-marker; sync'
vm_shutdown $B

# --- two at once ---------------------------------------------------------------
t=$(now)
start $T
start $A
up $T || die "$T: no sshd"
up $A || die "$A: no sshd"
r two_booted_s="$(since "$t") (both started together, both at sshd)"
r two_running="$(running)"
r two_ips="trunk=$(vm_ip $T) owner_a=$(vm_ip $A)"
r two_guest_cpu_mem="$(for n in $T $A; do printf '%s: %s cpus %s GiB; ' "$n" "$(vm_ssh "$n" 'sysctl -n hw.ncpu')" "$(($(vm_ssh "$n" 'sysctl -n hw.memsize') / 1073741824))"; done)"
# Both busy at once: 30 s of 4-way CPU load in each, timed together.
t=$(now)
for n in $T $A; do vm_ssh "$n" 'for i in 1 2 3 4; do (perl -e "\$e=time+30; 1 while time<\$e") & done; wait; echo done' >"$W/load-$n" & done
wait
r two_concurrent_load="wall_s=$(since "$t") (30 s each, 4 threads in each guest) ok=$(cat "$W"/load-* | grep -c done)/2"
r host_two_running="$(host_mem)"
TRUNK_BOOT=$(boot_marker $T)

# --- a third: refused? ------------------------------------------------------------
t=$(now)
PATH="$SPIKE_SHIM_DIR:$PATH" PT_NETFW_POLICY="$(vm_policy $B)" PT_SHIM_LOG="$(vm_shim_log $B)" PT_NETFW_SUBNET="$(net $B)" \
	tart run --no-graphics --net-softnet $B </dev/null >"$W/third.out" 2>&1 &
pid=$!
while kill -0 "$pid" 2>/dev/null && [ "$(since "$t" | cut -d. -f1)" -lt 60 ]; do sleep 0.2; done
if kill -0 "$pid" 2>/dev/null; then
	r third="STARTED (still running after 60 s) running=$(running)"
	vm_stop $B 10
	wait "$pid"
else
	wait "$pid"
	rc=$?
	r third="tart_run_rc=$rc after_s=$(since "$t") says=$(tr '\n' ' ' <"$W/third.out")"
fi
r third_shim_log="$(tail -3 "$(vm_shim_log $B)" | sed 's/^[0-9:.]* \[[0-9]*\] //' | paste -sd'|' -)"
r after_third_running="$(running) trunk_still_answers=$(vm_ssh $T 'echo yes')"

# --- switch the owner: graceful stop of A, start of existing B, to sshd -----------
t=$(now)
vm_shutdown $A
s1=$(since "$t")
t2=$(now)
start $B
vm_wait_ssh $B 300
s2=$(since "$t2")
r switch_graceful="total_s=$(since "$t") stop_a_s=$s1 start_b_to_sshd_s=$s2 marker=$(vm_ssh $B 'cat ~/owner-marker') running=$(running)"

# --- switch back with tart stop (immediate power-off) -------------------------------
t=$(now)
vm_stop $B 10
s1=$(since "$t")
t2=$(now)
start $A
vm_wait_ssh $A 300
s2=$(since "$t2")
r switch_tart_stop="total_s=$(since "$t") stop_b_s=$s1 start_a_to_sshd_s=$s2 running=$(running)"

# --- and once more, graceful, to see the spread -------------------------------------
t=$(now)
vm_shutdown $A
s1=$(since "$t")
t2=$(now)
start $B
vm_wait_ssh $B 300
s2=$(since "$t2")
r switch_graceful_2="total_s=$(since "$t") stop_a_s=$s1 start_b_to_sshd_s=$s2 running=$(running)"

r trunk_undisturbed="same_boot=$([ "$(boot_marker $T)" = "$TRUNK_BOOT" ] && echo yes || echo NO) uptime=$(vm_ssh $T uptime | sed 's/^ *//')"

for n in $T $A $B; do vm_running "$n" && vm_shutdown "$n"; done
r left_running_before_delete="$(running)"
for n in $T $A $B; do vm_delete "$n"; done
trap 'rm -rf "$W"' EXIT
spike_images_check
r left_running="$(running)"
