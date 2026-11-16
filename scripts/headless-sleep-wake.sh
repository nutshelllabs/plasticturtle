#!/bin/bash
# headless-sleep-wake.sh — PERSON-RUN: what does a host sleep do to a held VM?
#
# It answers the question elf needs: does in-guest state (processes, tmp)
# survive a host sleep, and do `vm get` and reverse_ports recover by
# themselves? An unattended session cannot run it (nothing can wake the host
# for it), so a person runs it at a terminal on the Mac:
#
#   make build && scripts/headless-sleep-wake.sh
#
# Using only `plasticturtle vm …` it creates a held VM with a reverse port to a
# host loopback stub, starts a long-lived guest process with a unique argv,
# records the guest's boot identity, then asks you to sleep the Mac for at
# least 2 minutes and wake it. After you press Enter it records what survived,
# then does `vm stop` + `vm start`, checks the reverse port again, and deletes
# the VM. The result block goes into doc/headless-contract.md's "Sleep and
# wake" section, above the marker comment. About 3 minutes plus the sleep.
#
# Knobs:
#   PT=<binary>            plasticturtle to drive (default: bin/plasticturtle)
#   HSW_IMAGE=<image>      image to clone (default: Golden Gate base)
#   HSW_DOC=<file>         write the result there instead of the contract doc
#   HSW_NO_PROMPT=1        plumbing test only: no sleep happens, and the
#                          result says NOT RUN
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
PT=${PT:-$ROOT/bin/plasticturtle}
IMAGE=${HSW_IMAGE:-ghcr.io/cirruslabs/macos-golden-gate-base:latest}
DOC=${HSW_DOC:-$ROOT/doc/headless-contract.md}
ANCHOR='<!-- headless-sleep-wake.sh inserts its result above this line -->'
KEY="headless-sleep-wake/$$"
VMPORT=18089
MIN_SLEEP=120

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
die() { log "FATAL: $*"; exit 1; }
now() { perl -MTime::HiRes=time -e 'printf "%.3f\n", time'; }
since() { awk -v a="$1" -v b="$(now)" 'BEGIN{printf "%.1f\n", b-a}'; }
# sec: the seconds of a sysctl timeval ("{ sec = N, usec = M } ...").
sec() { sed -n 's/^{ sec = \([0-9]*\),.*/\1/p'; }

[ -x "$PT" ] || die "no plasticturtle at $PT (run make build, or set PT)"
command -v jq >/dev/null || die "jq is required"
grep -qF "$ANCHOR" "$DOC" || die "no marker in $DOC"

W=$(mktemp -d "${TMPDIR:-/tmp}/hsw.XXXXXX")
STUB=
cleanup() {
	[ -n "$STUB" ] && kill "$STUB" 2>/dev/null
	"$PT" vm delete --key "$KEY" --json >/dev/null 2>&1
	rm -rf "$W"
}
trap cleanup EXIT

note() { echo "- $*" >>"$W/notes"; log "$*"; }
vm() { "$PT" vm "$@" --json; }
gx() { "$PT" vm exec --key "$KEY" -- "$@"; }
# gsys NAME: a guest sysctl value.
gsys() { gx sysctl -n "$1" 2>/dev/null; }
# reverse_ok: the guest reaches the host stub through the reverse port.
reverse_ok() { [ "$(gx curl -s --max-time 3 "http://127.0.0.1:$VMPORT/" 2>/dev/null)" = pong ]; }
# await_reverse LIMIT: seconds until reverse_ok, or "no" after LIMIT seconds.
await_reverse() {
	local t; t=$(now)
	while [ "$(since "$t" | cut -d. -f1)" -lt "$1" ]; do
		reverse_ok && { since "$t"; return; }
		sleep 0.5
	done
	echo no
}
# conn: what `vm get` says about the VM and the supervisor's connection.
conn() { vm get --key "$KEY" | jq -c '{state, ready, supervisor}'; }

# The host end of the reverse port: a loopback stub that answers "pong".
perl -MIO::Socket::INET -e '
	my $s = IO::Socket::INET->new(LocalAddr => "127.0.0.1", LocalPort => 0, Listen => 16, ReuseAddr => 1) or die "listen: $!";
	open my $f, ">", $ARGV[0] or die; print $f $s->sockport, "\n"; close $f;
	while (my $c = $s->accept) { <$c>; print $c "HTTP/1.0 200 OK\r\nContent-Length: 4\r\n\r\npong"; close $c }
' "$W/stub-port" &
STUB=$!
disown "$STUB"
for _ in 1 2 3 4 5 6 7 8 9 10; do [ -s "$W/stub-port" ] && break; sleep 0.2; done
HOSTPORT=$(cat "$W/stub-port" 2>/dev/null) || die "host stub did not start"

# 1. A held VM with a reverse port to the stub.
CFG=$(jq -nc --arg i "$IMAGE" --argjson v "$VMPORT" --argjson h "$HOSTPORT" \
	'{image: $i, network: {policy: "open"}, reverse_ports: [{vm_port: $v, host_port: $h}]}')
t=$(now)
out=$(echo "$CFG" | vm create --key "$KEY" --config -) || die "vm create failed: $out"
log "created $(echo "$out" | jq -r .name) in $(since "$t") s"
reverse_ok || die "the reverse port does not reach the host stub before the sleep"

# 2. A long-lived guest process with a unique argv, detached from the exec.
MARK="hsw-$$-$RANDOM"
gx sh -c "echo $MARK >/tmp/$MARK; nohup /bin/sh -c 'while :; do sleep 5; done; : $MARK' </dev/null >/dev/null 2>&1 & echo \$!" >"$W/pid" ||
	die "could not start the guest process"
GPID=$(tr -d '[:space:]' <"$W/pid")
gproc() { gx ps -o args= -p "$GPID" 2>/dev/null | grep -qF "$MARK" && echo yes || echo no; }
[ "$(gproc)" = yes ] || die "guest process $GPID is not running"

# 3. The guest's identity before the sleep.
UUID0=$(gsys kern.bootsessionuuid)
BOOT0=$(gsys kern.boottime | sec)
WAKE0=$(gsys kern.waketime | sec)
UP0=$(gx uptime)
HSLEEP0=$(sysctl -n kern.sleeptime | sec)
T0=$(date '+%Y-%m-%d %H:%M:%S')
note "before sleep ($T0): guest boot session $UUID0, kern.boottime $BOOT0, kern.waketime $WAKE0, uptime [$(echo "$UP0" | sed 's/^ *//')], process $GPID alive $(gproc), /tmp marker $(gx cat "/tmp/$MARK" 2>/dev/null | grep -qF "$MARK" && echo present || echo MISSING); vm get $(conn); host $(sw_vers -productVersion), $("$PT" vm version --json | jq -c .)"

# 4. The sleep.
if [ -z "${HSW_NO_PROMPT:-}" ]; then
	[ -t 0 ] || die "run this at a terminal: it waits for you to sleep and wake the Mac"
	cat >&2 <<EOF

  The held VM $KEY is running, with guest 127.0.0.1:$VMPORT forwarded to a
  host stub. Now put the Mac to sleep (Apple menu > Sleep, or close the lid).
  Leave it asleep for at least $((MIN_SLEEP / 60)) minutes, then wake it and log in.
  Then come back here and press Enter.

EOF
	read -r _
fi
T1=$(date '+%Y-%m-%d %H:%M:%S')
pmset -g log 2>/dev/null | awk -v t0="$T0" '($1" "$2) >= t0' | grep -E ' (Sleep|Wake|DarkWake) ' |
	sed 's/  */ /g' | cut -c1-160 >"$W/pmset"
SLEEPS=$(grep -c ' Sleep ' "$W/pmset")
HSLEEP1=$(sysctl -n kern.sleeptime | sec)
HWAKE1=$(sysctl -n kern.waketime | sec)
SLEPT=0
[ "$HSLEEP1" != "$HSLEEP0" ] && SLEPT=$((HWAKE1 - HSLEEP1))
note "host sleep entries in pmset log since $T0: $SLEEPS$( [ "$SLEEPS" -gt 0 ] && printf ' (first: %s; last wake: %s)' "$(grep -m1 ' Sleep ' "$W/pmset")" "$(grep ' Wake ' "$W/pmset" | tail -1)"); last host sleep lasted ${SLEPT} s (kern.waketime - kern.sleeptime)"

# 5. What survived, before anything is touched.
note "after wake ($T1): vm get $(conn)"
RTT=$(await_reverse 120)
note "reverse port answered again ${RTT} s after Enter$( [ "$RTT" = no ] && echo ' (NOT within 120 s)')"
UUID1=$(gsys kern.bootsessionuuid)
BOOT1=$(gsys kern.boottime | sec)
WAKE1=$(gsys kern.waketime | sec)
ALIVE=$(gproc)
TMPOK=$(gx cat "/tmp/$MARK" 2>/dev/null | grep -qF "$MARK" && echo yes || echo NO)
SAME=$([ -n "$UUID1" ] && [ "$UUID1" = "$UUID0" ] && echo yes || echo NO)
CLOCK=$(($(gx date +%s) - $(date +%s)))
note "same guest boot session: $SAME ($UUID1); process $GPID alive: $ALIVE; /tmp marker intact: $TMPOK"
note "guest kern.boottime moved $((BOOT1 - BOOT0)) s against a host sleep of ${SLEPT} s; guest kern.waketime $WAKE0 -> $WAKE1; uptime now [$(gx uptime | sed 's/^ *//')]; guest clock minus host clock: ${CLOCK} s"
note "vm get after the checks: $(conn)"

# 6. A stop and a start bring the reverse port back.
t=$(now)
vm stop --key "$KEY" >"$W/stop" || note "vm stop failed: $(cat "$W/stop")"
note "vm stop: $(jq -c . "$W/stop" 2>/dev/null) in $(since "$t") s"
t=$(now)
vm start --key "$KEY" >"$W/start" || note "vm start failed: $(cat "$W/start")"
note "vm start: state $(jq -r .state "$W/start" 2>/dev/null) in $(since "$t") s; reverse port answered $(await_reverse 60) s after; vm get $(conn)"
vm delete --key "$KEY" >/dev/null && note "vm deleted"

if [ -n "${HSW_NO_PROMPT:-}" ] || [ "$SLEEPS" -eq 0 ]; then
	VERDICT="NOT RUN (no host sleep recorded between the two checks)"
elif [ "$SLEPT" -lt "$MIN_SLEEP" ]; then
	VERDICT="NOT RUN (the host slept ${SLEPT} s, under ${MIN_SLEEP} s)"
else
	SURVIVES=$([ "$SAME" = yes ] && [ "$ALIVE" = yes ] && [ "$TMPOK" = yes ] && echo YES || echo NO)
	VERDICT="RAN. In-guest state survives a host sleep: $SURVIVES. reverse_ports recovered by itself: $([ "$RTT" = no ] && echo NO || echo "yes, ${RTT} s")"
fi
{
	echo "**Sleep/wake, person-run $(date '+%Y-%m-%d %H:%M'): $VERDICT.**"
	echo
	cat "$W/notes"
	echo
} >"$W/block"
awk -v anchor="$ANCHOR" -v block="$W/block" '$0 == anchor { while ((getline l < block) > 0) print l } { print }' \
	"$DOC" >"$W/doc" && cat "$W/doc" >"$DOC"
log "headless sleep/wake: $VERDICT — written to $DOC"
