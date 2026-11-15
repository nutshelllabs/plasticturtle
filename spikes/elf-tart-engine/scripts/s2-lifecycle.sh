#!/bin/bash
# s2-lifecycle.sh — S1 boot check + S2 scripted lifecycle, timed.
#
# clone -> run (restricted policy, hardened shim) -> sshd -> graceful stop ->
# run again on the same clone -> sshd -> stop -> delete. No terminal is ever
# attached to the VM. Prints a "RESULT key=value" line per measurement.
#
# Usage: s2-lifecycle.sh [vm-name]   (default elfspike-s2; deleted at the end)
set -euo pipefail
. "$(dirname "$0")/lib.sh"

NAME=${1:-elfspike-s2}
trap 'spike_cleanup' EXIT
r() { echo "RESULT $*"; }

r tart_version="$(tart --version)"
r image="$SPIKE_IMAGE"
r shim="$SPIKE_SHIM_DIR/softnet sha256=$(shasum -a 256 "$SPIKE_SHIM_DIR/softnet" | cut -c1-16)"

free0=$(data_free_kb)
t=$(now); vm_clone "$NAME"; r clone_s="$(since "$t")"
free1=$(data_free_kb)
r clone_disk_mib=$(((free0 - free1) / 1024))
r clone_apparent="$(du -sh -A "$HOME/.tart/vms/$NAME" | cut -f1) allocated_per_du=$(du -sh "$HOME/.tart/vms/$NAME" | cut -f1)"

t=$(now); vm_start "$NAME"
vm_wait_ssh "$NAME" 400 || { tail -20 "$(vmdir "$NAME")/tart-run.log"; die "first boot: no sshd"; }
r boot1_to_sshd_s="$(since "$t")" ip="$VM_IP"
vm_authorize "$NAME"
r guest="$(vm_ssh "$NAME" 'sw_vers -productVersion; sw_vers -buildVersion' | paste -sd' ' -)"
# Which softnet did tart spawn, with what argv and stdin? (The shim's own log
# is root-owned 0600 — the shim is setuid root — so read the process table.)
r vm_mac="$(tart get "$NAME" --format json | jq -r '.MACAddress // .macAddress // empty')"
r softnet_proc="$(ps -axo user=,ppid=,command= | grep '[s]oftnet --vm-fd' | paste -sd'|' -)"
r tart_run_pid="$(cat "$(vmdir "$NAME")/tart-run.pid")"
r shim_log="$(ls -l "$(vmdir "$NAME")/softnet-shim.log" | awk '{print $1, $3}')"

# First stop: graceful (guest shuts down). Second stop below: `tart stop`.
t=$(now); vm_shutdown "$NAME" 120; r stop1_graceful_guest_shutdown_s="$(since "$t")"
free2=$(data_free_kb)
r disk_after_first_boot_mib=$(((free0 - free2) / 1024))

t=$(now); vm_start "$NAME"
vm_wait_ssh "$NAME" 400 || die "second boot: no sshd"
r boot2_to_sshd_s="$(since "$t")" ip="$VM_IP"
r exec_after_restart="$(vm_ssh "$NAME" 'echo ok; uptime')"

t=$(now); vm_stop "$NAME" 60; r stop2_tart_stop_s="$(since "$t")"
free3=$(data_free_kb)
r disk_after_second_boot_mib=$(((free0 - free3) / 1024))

t=$(now); vm_delete "$NAME"; r delete_s="$(since "$t")"
free4=$(data_free_kb)
r disk_after_delete_mib=$(((free0 - free4) / 1024))
trap - EXIT
