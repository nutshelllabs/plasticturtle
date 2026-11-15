#!/bin/bash
# s8-recovery.sh — S8: a stop then a start brings the same clone back, disk
# intact, after each of:
#   1  the `tart run` process is killed (SIGKILL)
#   2  the shim is killed (SIGKILL)
#   3a the guest's sshd goes away (launchctl bootout)
#   3b the guest freezes (its Virtualization XPC process is SIGSTOPped)
# Before each fault a marker line is appended and synced; after the restart the
# whole marker file and a 64 MiB file written at the start are checked.
#
# NEVER deletes. elfspike-s8 is left stopped, for s8-sleep-wake.sh.
# Usage: s8-recovery.sh   (S8_CASES="1 3b" for a subset)
set -uo pipefail
. "$(dirname "$0")/lib.sh"

NAME=elfspike-s8
r() { echo "RESULT $*"; }
want() { case " ${S8_CASES:-1 2 3a 3b} " in *" $1 "*) return 0 ;; esac; return 1; }
PIDF=$(vmdir "$NAME")/tart-run.pid

state() { # one line: tart's view, the processes, and whether ssh answers
	local tr=no sh=no xpc ssh
	kill -0 "$(cat "$PIDF" 2>/dev/null)" 2>/dev/null && tr=yes
	pgrep -f "softnet --vm-fd 0 --vm-mac-address $MAC" >/dev/null && sh=yes
	xpc=$(pgrep -f com.apple.Virtualization.VirtualMachine | wc -l | tr -d ' ')
	ssh=$(vm_ssh "$NAME" -o ConnectTimeout=4 'echo yes' 2>&1 | tail -1)
	echo "tart_list=$(vm_running "$NAME" && echo running || echo stopped) tart_run=$tr shim=$sh vz_xpc_procs=$xpc ssh=[${ssh:-none}]"
}
# recover LABEL: `tart stop`, then start, to sshd; then check the disk.
recover() {
	local label=$1 t out rc
	t=$(now)
	out=$(tart stop --timeout 10 "$NAME" 2>&1)
	rc=$?
	# Wait for tart run to go; if it will not, that is a finding, then kill it.
	local t1 pid
	pid=$(cat "$PIDF" 2>/dev/null)
	t1=$(now)
	while kill -0 "$pid" 2>/dev/null && [ "$(since "$t1" | cut -d. -f1)" -lt 30 ]; do sleep 0.2; done
	if kill -0 "$pid" 2>/dev/null; then
		r "${label}_stop=tart_stop_rc=$rc says=[$out] tart_run_STILL_ALIVE_after_30s: $(state)"
		return 1
	fi
	r "${label}_stop=rc=$rc says=[$(echo "$out" | tr '\n' ' ')] stop_s=$(since "$t") then: $(state)"
	t=$(now)
	vm_start "$NAME"
	vm_wait_ssh "$NAME" 300 || { r "${label}_start=NO_SSHD $(tail -3 "$(vmdir "$NAME")/tart-run.log" | tr '\n' ' ')"; return 1; }
	r "${label}_start=to_sshd_s=$(since "$t")"
	check "$label"
}
check() {
	r "$1_disk=markers=$(vm_ssh "$NAME" 'wc -l <~/s8-marker | tr -d " "')/$MARKS last=[$(vm_ssh "$NAME" 'tail -1 ~/s8-marker')] marker_sha_ok=$([ "$(vm_ssh "$NAME" 'shasum ~/s8-marker | cut -c1-40')" = "$(printf '%s' "$EXPECT" | shasum | cut -c1-40)" ] && echo yes || echo NO) big_sha_ok=$([ "$(vm_ssh "$NAME" 'shasum -a 256 ~/s8-big | cut -c1-64')" = "$BIG" ] && echo yes || echo NO)"
}
EXPECT= MARKS=0
mark() { # append a synced marker line, and remember what the file must hold
	local line="$1 $(date -u +%FT%TZ)"
	vm_ssh "$NAME" "echo '$line' >>~/s8-marker; sync"
	EXPECT="$EXPECT$line
"
	MARKS=$((MARKS + 1))
}

if ! tart list --source local --format json | jq -e --arg n "$NAME" 'any(.[]; .Name == $n)' >/dev/null; then
	vm_clone "$NAME"
	spike_images_check
fi
MAC=$(tart get "$NAME" --format json | jq -r '.MACAddress // .macAddress // empty')
vm_running "$NAME" || vm_start "$NAME"
vm_wait_ssh "$NAME" 300 || die "no sshd"
vm_authorize "$NAME" || die "cannot install key"
vm_ssh "$NAME" 'rm -f ~/s8-marker; head -c 67108864 /dev/urandom >~/s8-big; sync'
BIG=$(vm_ssh "$NAME" 'shasum -a 256 ~/s8-big | cut -c1-64')
r start="mac=$MAC big_sha=${BIG:0:16} $(state)"

if want 1; then
	mark "before case 1 (kill tart run)"
	kill -KILL "$(cat "$PIDF")"
	sleep 5
	r "case1_after_kill=$(state)"
	recover case1
fi

if want 2; then
	mark "before case 2 (kill shim)"
	pkill -KILL -f "softnet --vm-fd 0 --vm-mac-address $MAC"
	sleep 10
	r "case2_after_kill=$(state)"
	r "case2_tart_run_log=$(tail -2 "$(vmdir "$NAME")/tart-run.log" | tr '\n' ' ')"
	recover case2
fi

if want 3a; then
	mark "before case 3a (sshd gone)"
	vm_ssh "$NAME" 'sudo -n launchctl bootout system/com.openssh.sshd' 2>/dev/null
	sleep 3
	r "case3a_after=$(state) banner=[$(nc -G 3 -w 3 "$(vm_ip "$NAME")" 22 </dev/null 2>&1 | head -1)]"
	recover case3a
fi

if want 3b; then
	mark "before case 3b (guest frozen)"
	xpc=$(pgrep -f com.apple.Virtualization.VirtualMachine)
	if [ "$(echo "$xpc" | wc -l | tr -d ' ')" != 1 ]; then
		r "case3b=NOT RUN: expected exactly one Virtualization XPC process, found [$xpc]"
	else
		kill -STOP "$xpc"
		sleep 3
		r "case3b_after_freeze=$(state) xpc_pid=$xpc xpc_state=$(ps -o stat= -p "$xpc")"
		if ! recover case3b; then
			# tart stop could not reach a frozen VM: what a supervisor must do next.
			t=$(now)
			kill -KILL "$xpc" 2>/dev/null
			pid=$(cat "$PIDF")
			while kill -0 "$pid" 2>/dev/null && [ "$(since "$t" | cut -d. -f1)" -lt 30 ]; do sleep 0.2; done
			r "case3b_kill_xpc=tart_run_exited_after_s=$(since "$t") $(state)"
			kill -0 "$pid" 2>/dev/null && { kill -KILL "$pid"; sleep 2; r "case3b_kill_tart_run=$(state)"; }
			t=$(now)
			vm_start "$NAME"
			vm_wait_ssh "$NAME" 300 && r "case3b_start=to_sshd_s=$(since "$t")" && check case3b
		fi
	fi
fi

vm_running "$NAME" && vm_shutdown "$NAME"
r end="$(state | sed 's/ ssh=.*//') kept=$NAME (stopped, not deleted; s8-sleep-wake.sh uses it)"
spike_images_check
r left_running="$(tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")')"
