#!/bin/bash
# s8-sleep-wake.sh — S8's last sub-step, PERSON-RUN: does a VM behind the shim
# survive the host sleeping, and does a stop then a start still bring the same
# clone back with its disk intact afterwards?
#
# An unattended session cannot do this (nothing can wake the host for it), so a
# person runs it at a terminal on the Mac:
#
#   cd spikes/elf-tart-engine/scripts && ./s8-sleep-wake.sh
#
# It boots elfspike-s8 (left stopped by s8-recovery.sh; cloned if missing),
# writes a synced marker, then asks you to sleep and wake the Mac. After you
# press Enter it records what survived, does `tart stop` + start, checks the
# marker, shuts the guest down (the clone is kept), and inserts the result into
# ../findings.md under S8. About 2 minutes plus however long the Mac sleeps.
#
# S8_NO_PROMPT=1 skips the wait (plumbing test only: no sleep happens, and the
# result says so). S8_FINDINGS=<file> writes the result somewhere else.
set -uo pipefail
. "$(dirname "$0")/lib.sh"

NAME=elfspike-s8
FINDINGS=${S8_FINDINGS:-$(cd "$(dirname "$0")/.." && pwd)/findings.md}
ANCHOR='<!-- s8-sleep-wake.sh inserts its result above this line -->'
grep -qF "$ANCHOR" "$FINDINGS" || die "no S8 anchor in $FINDINGS"
W=$(mktemp -d "${TMPDIR:-/tmp}/s8sw.XXXXXX")
trap 'rm -rf "$W"' EXIT
PIDF=$(vmdir "$NAME")/tart-run.pid
note() { echo "- $*" >>"$W/notes"; log "$*"; }
gsha() { vm_ssh "$NAME" -o ConnectTimeout=4 'shasum ~/s8-marker | cut -c1-40' 2>/dev/null; }
boottime() { vm_ssh "$NAME" -o ConnectTimeout=4 'sysctl -n kern.boottime | sed "s/^{ sec = \([0-9]*\),.*/\1/"' 2>/dev/null; }
alive() { kill -0 "$1" 2>/dev/null && echo yes || echo no; }

if ! tart list --source local --format json | jq -e --arg n "$NAME" 'any(.[]; .Name == $n)' >/dev/null; then
	vm_clone "$NAME"
	spike_images_check
fi
MAC=$(tart get "$NAME" --format json | jq -r '.MACAddress // .macAddress // empty')
vm_running "$NAME" || vm_start "$NAME"
vm_wait_ssh "$NAME" 300 || die "elfspike-s8 did not reach sshd; nothing recorded"
vm_authorize "$NAME" || die "cannot install the spike key"
vm_ssh "$NAME" "echo 'before host sleep $(date -u +%FT%TZ)' >>~/s8-marker; sync"
SHA0=$(gsha) BOOT0=$(boottime) TARTPID=$(cat "$PIDF")
SHIMPID=$(pgrep -f "softnet --vm-fd 0 --vm-mac-address $MAC" | head -1)
T0=$(date '+%Y-%m-%d %H:%M:%S')
note "before sleep ($T0): tart run pid $TARTPID, shim pid ${SHIMPID:-none}, marker $(vm_ssh "$NAME" 'wc -l <~/s8-marker | tr -d " "') lines sha ${SHA0:0:12}, guest boot $BOOT0, host $(sw_vers -productVersion), tart $(tart --version)"

if [ -z "${S8_NO_PROMPT:-}" ]; then
	[ -t 0 ] || die "run this at a terminal: it waits for you to sleep and wake the Mac"
	cat >&2 <<'EOF'

  The VM elfspike-s8 is running behind the shim.
  Now put the Mac to sleep (Apple menu > Sleep, or close the lid).
  Leave it asleep for at least 2 minutes, then wake it and log in.
  Then come back here and press Enter.

EOF
	read -r _
fi
T1=$(date '+%Y-%m-%d %H:%M:%S')

# Did the host really sleep? pmset's log, entries since T0.
pmset -g log 2>/dev/null | awk -v t0="$T0" '($1" "$2) >= t0' | grep -E ' (Sleep|Wake|DarkWake) ' |
	sed 's/  */ /g' | cut -c1-160 >"$W/pmset"
SLEEPS=$(grep -c ' Sleep ' "$W/pmset")
note "host sleep entries in pmset log since $T0: $SLEEPS$( [ "$SLEEPS" -gt 0 ] && printf ' (first: %s; last wake: %s)' "$(grep -m1 ' Sleep ' "$W/pmset")" "$(grep ' Wake ' "$W/pmset" | tail -1)")"

# What survived the sleep, before anything is touched.
note "after wake ($T1): tart run alive=$(alive "$TARTPID"), shim alive=$(alive "${SHIMPID:-0}"), tart list says $(vm_running "$NAME" && echo running || echo stopped)"
t=$(now) first=
while [ "$(since "$t" | cut -d. -f1)" -lt 60 ]; do
	if vm_ssh "$NAME" -o ConnectTimeout=4 true 2>/dev/null; then first=$(since "$t"); break; fi
	sleep 1
done
if [ -n "$first" ]; then
	note "ssh answered ${first}s after Enter; same guest boot: $([ "$(boottime)" = "$BOOT0" ] && echo yes || echo NO); guest clock minus host clock: $(($(vm_ssh "$NAME" 'date +%s') - $(date +%s))) s; marker intact: $([ "$(gsha)" = "$SHA0" ] && echo yes || echo NO)"
	note "shim still filtering: denied-name lookup in the guest gives $(vm_ssh "$NAME" 'dig +tries=1 +time=3 elf-sleep-probe.example.com | awk "/status:/{print \$6}"' | tr -d ,) (shim log DENY lines for it: $(grep -c 'elf-sleep-probe' "$(vm_shim_log "$NAME")"))"
else
	note "ssh did NOT answer within 60 s of Enter"
fi

# The S8 check proper: a stop then a start brings the same clone back intact.
t=$(now)
out=$(tart stop --timeout 10 "$NAME" 2>&1)
rc=$?
while kill -0 "$TARTPID" 2>/dev/null && [ "$(since "$t" | cut -d. -f1)" -lt 30 ]; do sleep 0.2; done
note "tart stop: rc $rc [$(echo "$out" | tr '\n' ' ')], tart run gone after $(since "$t") s: $( [ "$(alive "$TARTPID")" = no ] && echo yes || echo NO)"
if [ "$(alive "$TARTPID")" = yes ]; then kill -KILL "$TARTPID"; sleep 2; note "tart run had to be SIGKILLed"; fi
VM_IP=
t=$(now)
vm_start "$NAME"
if vm_wait_ssh "$NAME" 300; then
	SHA1=$(gsha)
	note "start to sshd: $(since "$t") s; new guest boot: $([ "$(boottime)" != "$BOOT0" ] && echo yes || echo NO); marker intact: $([ "$SHA1" = "$SHA0" ] && echo yes || echo NO)"
else
	SHA1=
	note "start: NO sshd within 300 s ($(tail -2 "$(vmdir "$NAME")/tart-run.log" | tr '\n' ' '))"
fi
vm_running "$NAME" && vm_shutdown "$NAME"
note "elfspike-s8 left stopped (kept); running VMs now: [$(tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")')]"

if [ -n "${S8_NO_PROMPT:-}" ] || [ "$SLEEPS" -eq 0 ]; then
	VERDICT="NOT RUN (no host sleep recorded between the two checks)"
elif [ -n "$SHA1" ] && [ "$SHA1" = "$SHA0" ]; then
	VERDICT=PASS
else
	VERDICT=FAIL
fi
{
	echo "**Sleep/wake, person-run $(date '+%Y-%m-%d %H:%M'): $VERDICT.**"
	echo
	cat "$W/notes"
	echo
} >"$W/block"
awk -v anchor="$ANCHOR" -v block="$W/block" '$0 == anchor { while ((getline l < block) > 0) print l } { print }' \
	"$FINDINGS" >"$W/findings" && cat "$W/findings" >"$FINDINGS"
log "S8 sleep/wake: $VERDICT — written to $FINDINGS"
