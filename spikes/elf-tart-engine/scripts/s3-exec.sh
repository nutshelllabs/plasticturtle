#!/bin/bash
# s3-exec.sh — S3: exec over plain `ssh -T` (no PTY) against a guest booted
# under the restricted policy and hardened shim. Prints "RESULT ..." lines.
#
# Usage: s3-exec.sh [vm-name]   (default elfspike-s3)
# The VM is cloned and booted here unless it is already running, and deleted at
# the end only if this script created it.
set -uo pipefail
. "$(dirname "$0")/lib.sh"

NAME=${1:-elfspike-s3}
r() { echo "RESULT $*"; }
# S3_STEPS selects sections, e.g. S3_STEPS="b e" (default: all of a..h).
want() { case " ${S3_STEPS:-a b c d e f g h} " in *" $1 "*) return 0 ;; esac; return 1; }
W=$(mktemp -d "${TMPDIR:-/tmp}/s3.XXXXXX")
created=
cleanup() {
	[ -n "${HTTP_PID:-}" ] && kill "$HTTP_PID" 2>/dev/null
	[ -n "$created" ] && vm_delete "$NAME"
	rm -rf "$W"
}
trap cleanup EXIT

if ! vm_running "$NAME"; then
	vm_clone "$NAME"
	created=1
	vm_start "$NAME"
fi
vm_wait_ssh "$NAME" 400 || die "no sshd"
vm_authorize "$NAME" || die "cannot install key"
r guest_ssh="$(vm_ssh "$NAME" 'ssh -V 2>&1')" client_ssh="$(ssh -V 2>&1)"

# --- (a) environment over the SSH env request -------------------------------
if want a; then
# macOS launches sshd per connection, so a drop-in takes effect on the next one.
vm_ssh "$NAME" 'sudo -n sh -c "printf \"AcceptEnv ELF_SPIKE_*\n\" > /etc/ssh/sshd_config.d/050-elf-spike.conf"'
r a_acceptenv_effective="$(vm_ssh "$NAME" 'sudo -n sshd -T 2>/dev/null | grep -i ^acceptenv | paste -sd" " -')"
r a_setenv="$(vm_ssh "$NAME" -o SetEnv=ELF_SPIKE_TOKEN=tok-setenv-123 'printenv ELF_SPIKE_TOKEN || echo MISSING')"
r a_sendenv="$(ELF_SPIKE_TOKEN=tok-sendenv-456 vm_ssh "$NAME" -o SendEnv=ELF_SPIKE_TOKEN 'printenv ELF_SPIKE_TOKEN || echo MISSING')"
r a_refused_guest="$(vm_ssh "$NAME" -o SetEnv=NOT_ACCEPTED=x 'printenv NOT_ACCEPTED || echo MISSING')"
# What the client itself sees for an accepted vs a refused name.
vm_ssh "$NAME" -v -o SetEnv=ELF_SPIKE_TOKEN=x true 2>"$W/v-ok" || true
vm_ssh "$NAME" -v -o SetEnv=NOT_ACCEPTED=x true 2>"$W/v-no" || true
r a_client_v_accepted="$(grep -i 'env' "$W/v-ok" | grep -iv 'environment\|sendenv' | paste -sd'|' -)"
r a_client_v_refused="$(grep -i 'env' "$W/v-no" | grep -iv 'environment\|sendenv' | paste -sd'|' -)"
r a_server_log="$(vm_ssh "$NAME" 'log show --last 2m --predicate "process == \"sshd\" OR process == \"sshd-session\"" 2>/dev/null | grep -i "env\|NOT_ACCEPTED" | tail -3 | paste -sd"|" -')"
fi

# --- (b) 100 MB byte-exact over stdin and stdout ----------------------------
if want b; then
head -c 104857600 /dev/urandom >"$W/blob"
h0=$(shasum -a 256 "$W/blob" | cut -d' ' -f1)
t=$(now)
hin=$(vm_ssh "$NAME" 'cat >/tmp/elfspike-blob && shasum -a 256 /tmp/elfspike-blob | cut -d" " -f1' <"$W/blob")
r b_upload_s="$(since "$t")" match="$([ "$h0" = "$hin" ] && echo yes || echo NO)" sha="$h0"
t=$(now)
hout=$(vm_ssh "$NAME" 'cat /tmp/elfspike-blob' | shasum -a 256 | cut -d' ' -f1)
r b_download_s="$(since "$t")" match="$([ "$h0" = "$hout" ] && echo yes || echo NO)"
t=$(now)
hrt=$(vm_ssh "$NAME" 'cat' <"$W/blob" | shasum -a 256 | cut -d' ' -f1)
r b_roundtrip_s="$(since "$t")" match="$([ "$h0" = "$hrt" ] && echo yes || echo NO)"
vm_ssh "$NAME" 'rm -f /tmp/elfspike-blob'
fi

# --- (c) longest single argument ------------------------------------------
if want c; then
argok() { # N: does an N-byte argument reach the guest intact?
	local s got
	s=$(head -c "$1" /dev/zero | tr '\0' a)
	got=$(vm_ssh "$NAME" printf %s "$s" "|" wc -c 2>/dev/null | tr -d ' ')
	[ "$got" = "$1" ]
}
lo=1 hi=1048576
while [ $((hi - lo)) -gt 64 ]; do
	mid=$(((lo + hi) / 2))
	if argok "$mid"; then lo=$mid; else hi=$mid; fi
done
r c_longest_arg_bytes="~$lo (fails by $hi)"
s=$(head -c "$hi" /dev/zero | tr '\0' a)
r c_failure_text="$(vm_ssh "$NAME" printf %s "$s" "|" wc -c 2>&1 | head -2 | paste -sd'|' -)"
fi

# --- (d) exit codes --------------------------------------------------------
if want d; then
codes=
for c in 0 1 2 42 127 254; do
	vm_ssh "$NAME" "exit $c"
	codes="$codes $c->$?"
done
vm_ssh "$NAME" 'kill -TERM $$'
codes="$codes SIGTERM->$?"
vm_ssh "$NAME" 'no-such-command-xyz' 2>/dev/null
codes="$codes notfound->$?"
r d_exit_codes="$codes"
fi

# --- (e) killing the ssh client --------------------------------------------
# Each remote command gives the process under test a unique argv (PAT) so the
# guest can pgrep it; the host kills the ssh client whose argv carries PAT.
# Note: zsh (the guest login shell) execs a lone simple command, so a trailing
# "# comment" marker never appears in the guest's process table.
remote_alive() { vm_ssh "$NAME" "pgrep -f '$1' >/dev/null && echo alive || echo gone"; }
probe_kill() { # label signal stdin-mode pattern remote-cmd
	local label=$1 sig=$2 mode=$3 pat=$4 cmd=$5 pid
	case $mode in
	devnull) vm_ssh "$NAME" "$cmd" </dev/null >/dev/null 2>&1 & ;;
	held) sleep 6001 | vm_ssh "$NAME" "$cmd" >/dev/null 2>&1 & ;;
	esac
	pid=$!
	sleep 3
	r "e_$label stdin=$mode before_kill=$(remote_alive "$pat")"
	pkill -"$sig" -f "ssh .*$pat" || kill -"$sig" "$pid"
	sleep 5
	r "e_$label stdin=$mode after_client_SIG$sig=$(remote_alive "$pat")"
	vm_ssh "$NAME" "pkill -f '$pat'" || true
	pkill -f "sleep 6001" 2>/dev/null || true
	wait "$pid" 2>/dev/null || true
}
if want e; then
	probe_kill sleep KILL devnull 'sleep 3001' 'sleep 3001'
	probe_kill sleep KILL held 'sleep 3002' 'sleep 3002'
	probe_kill sleep TERM devnull 'sleep 3003' 'sleep 3003'
	probe_kill stdin-reader KILL held 'count=999999937' 'dd of=/dev/null bs=1 count=999999937'
	probe_kill writer-ignores-errors KILL devnull 'elfspike-w1' 'while :; do date; sleep 1; done; : elfspike-w1'
	probe_kill writer-stops-on-error KILL devnull 'elfspike-w2' 'while date; do sleep 1; done; : elfspike-w2'
fi

# --- (f) a second ssh ends the first's whole process group -----------------
if want f; then
probe_pgkill() { # label kill-command-template (PGID substituted)
	local label=$1 tmpl=$2 marker pid pgid left
	marker="elfspike-pg-$label"
	vm_ssh "$NAME" "sh -c 'ps -o pgid= -p \$\$ >/tmp/$marker.pgid; sleep 3011 & sleep 3012 & (sleep 3013; :) & wait' # $marker" \
		</dev/null >/dev/null 2>&1 &
	pid=$!
	sleep 3
	pgid=$(vm_ssh "$NAME" "tr -d ' ' </tmp/$marker.pgid")
	r "f_$label pgid=$pgid members_before=$(vm_ssh "$NAME" "pgrep -g $pgid | wc -l | tr -d ' '")"
	vm_ssh "$NAME" "${tmpl//PGID/$pgid}"
	local rc=$?
	local t0
	t0=$(now)
	while kill -0 "$pid" 2>/dev/null && [ "$(since "$t0" | cut -d. -f1)" -lt 10 ]; do sleep 0.2; done
	left=$(vm_ssh "$NAME" "pgrep -g $pgid | wc -l | tr -d ' '")
	r "f_$label kill_rc=$rc members_after=$left first_ssh_exited=$(kill -0 "$pid" 2>/dev/null && echo NO || echo yes)"
	kill "$pid" 2>/dev/null
	vm_ssh "$NAME" "pkill -g $pgid; rm -f /tmp/$marker.pgid" || true
}
probe_pgkill pkill 'pkill -g PGID'
probe_pgkill kill 'kill -- -PGID'
fi

# --- (g) concurrent execs ---------------------------------------------------
if want g; then
for n in 2 8; do
	t=$(now)
	for i in $(seq "$n"); do vm_ssh "$NAME" 'sleep 5; echo done' >"$W/g$i" & done
	wait
	ok=$(cat "$W"/g* | grep -c done)
	r "g_concurrent n=$n wall_s=$(since "$t") ok=$ok"
	rm -f "$W"/g*
done
fi

# --- (h) remote forward under the image's default sshd config --------------
if want h; then
r h_forwarding_config="$(vm_ssh "$NAME" 'sudo -n sshd -T 2>/dev/null | grep -Ei "^(allowtcpforwarding|gatewayports|permitlisten|disableforwarding) " | paste -sd" " -')"
mkdir -p "$W/www" && echo "hello-from-host-$$" >"$W/www/x"
port=$((20000 + RANDOM % 10000))
(cd "$W/www" && exec python3 -m http.server --bind 127.0.0.1 "$port" >/dev/null 2>&1) &
HTTP_PID=$!
sleep 1
r h_remote_forward="$(vm_ssh "$NAME" -o ExitOnForwardFailure=yes -R "127.0.0.1:18080:127.0.0.1:$port" \
	'curl -s --max-time 5 http://127.0.0.1:18080/x || echo CURL_FAILED' 2>&1)" expected="hello-from-host-$$"
fi

vm_ssh "$NAME" 'sudo -n rm -f /etc/ssh/sshd_config.d/050-elf-spike.conf' || true
