#!/bin/bash
# s4-network.sh — S4: the hardened shim's restricted policy, live.
#
# Boots elfspike-s4 from the base image with allow=[github.com] and probes the
# firewall from inside the guest. Every probe's verdict is read back from the
# shim's own log (DENY lines), printed as "RESULT ..." lines.
#
#   a  allowed name connects          f  TCP to :53 (foreign host, and gateway)
#   b  denied name -> NXDOMAIN        g  no host port answers the guest
#   c  raw IP dropped                 h  remote forward guest->host loopback
#   d  IPv6 dropped                   i  SwiftPM resolve (re-confirm S6's set)
#   e  foreign resolver dropped       j  claude's domains (no token)
#   k  boots with a corrupt policy file fail
#
# Usage: s4-network.sh   (S4_STEPS="a b k" for a subset; S4_KEEP=1 keeps the VM)
set -uo pipefail
. "$(dirname "$0")/lib.sh"

NAME=elfspike-s4
SPIKE_ALLOW=${SPIKE_ALLOW:-github.com}
r() { echo "RESULT $*"; }
want() { case " ${S4_STEPS:-a b c d e f g h i j k} " in *" $1 "*) return 0 ;; esac; return 1; }
W=$(mktemp -d "${TMPDIR:-/tmp}/s4.XXXXXX")
LOG=$(vm_shim_log "$NAME")
created=
cleanup() {
	[ -n "${LISTEN_PID:-}" ] && kill "$LISTEN_PID" 2>/dev/null
	[ -n "${HTTP_PID:-}" ] && kill "$HTTP_PID" 2>/dev/null
	if [ -n "$created" ] && [ -z "${S4_KEEP:-}" ]; then vm_delete "$NAME"; fi
	rm -rf "$W"
}
trap cleanup EXIT

# mark / denies PATTERN: the shim log lines since the last mark that match.
mark() { MARK=$(wc -l <"$LOG" | tr -d ' '); }
denies() { tail -n +$((MARK + 1)) "$LOG" | grep -E "$1" | sed 's/^[0-9:.]* \[[0-9]*\] //' | sort | uniq -c | sed 's/^ *//' | paste -sd'|' -; }
gx() { vm_ssh "$NAME" bash -s -- "$@"; } # run stdin as a bash script in the guest

boot() {
	vm_running "$NAME" && vm_shutdown "$NAME"
	vm_start "$NAME"
	vm_wait_ssh "$NAME" 300 || die "no sshd"
	vm_authorize "$NAME" || die "cannot install key"
}

if ! tart list --source local --format json | jq -e --arg n "$NAME" 'any(.[]; .Name == $n)' >/dev/null; then
	vm_clone "$NAME"
	created=1
fi
spike_images_check
boot
r allow="$SPIKE_ALLOW" filter="$(grep -m1 'filter:' "$LOG" | sed 's/.*filter: //')"
GW=$(gx <<<'route -n get default | awk "/gateway/{print \$2}"')
r guest_ip="$VM_IP" gateway="$GW" resolver="$(gx <<<'scutil --dns | awk "/nameserver/{print \$3}" | sort -u | paste -sd, -')"

if want a; then
	mark
	r a_allowed="$(gx <<<'curl -sS -o /dev/null --max-time 15 -w "http=%{http_code} ip=%{remote_ip} dns_s=%{time_namelookup} total_s=%{time_total}" https://github.com/ 2>&1')"
	r a_denies_for_github="$(denies 'github')"
fi

if want b; then
	mark
	r b_dig="$(gx <<<'dig +tries=1 +time=5 elf-denied-probe.example.com | awk "/status:/{print \$6} /Query time/{print \$4 \$5}" | paste -sd" " -')"
	r b_curl="$(gx <<<'s=$(perl -MTime::HiRes=time -e "print time"); curl -sS --max-time 10 https://elf-denied-probe.example.com/ 2>&1 | head -1; perl -MTime::HiRes=time -e "printf \"elapsed_s=%.3f\n\", time-$s"' | paste -sd' ' -)"
	r b_shim="$(denies 'elf-denied-probe')"
	r b_upstream="none: the shim answered locally; a denied query never leaves (see filter.go handleDNSQuery)"
fi

if want c; then
	mark
	r c_raw_ip="$(gx <<<'curl -sS -o /dev/null --max-time 5 -w "http=%{http_code}" https://1.1.1.1/ 2>&1 | tail -1; nc -z -G 3 -w 3 93.184.215.14 80; echo nc_rc=$?' | paste -sd' ' -)"
	r c_shim="$(denies '1\.1\.1\.1|93\.184\.215\.14')"
fi

if want d; then
	mark
	r d_ipv6_guest_addrs="$(gx <<<'ifconfig en0 | awk "/inet6/{print \$2}" | paste -sd, -')"
	r d_ipv6="$(gx <<<'ping6 -c 2 -i 1 ff02::1%en0 2>&1 | grep -E "packets"; curl -6 -sS --max-time 5 "https://[2606:4700:4700::1111]/" 2>&1 | head -1' | paste -sd' ' -)"
	r d_shim="$(denies 'IPv6')"
fi

if want e; then
	mark
	r e_foreign_resolver="$(gx <<<'dig +tries=1 +time=3 @1.1.1.1 github.com 2>&1 | grep -E "timed out|status:|no servers" | head -1; dig +tries=1 +time=3 @8.8.8.8 github.com 2>&1 | grep -E "timed out|status:|no servers" | head -1' | paste -sd' ' -)"
	r e_shim="$(denies 'non-infrastructure resolver')"
fi

if want f; then
	mark
	r f_tcp53_foreign="$(gx <<<'nc -z -G 3 -w 3 8.8.8.8 53; echo nc_rc=$?' | tail -1)"
	r f_dns_over_tcp_gateway="$(gx "$GW" <<<'dig +tcp +tries=1 +time=3 @"$1" github.com 2>&1 | grep -E "timed out|status:|no servers|refused" | head -1')"
	r f_shim="$(denies 'non-UDP DNS')"
fi

if want g; then
	# A host listener on every interface. http.server logs one line per request
	# (with the client address) to stderr, which is the accept count.
	LAN=$(ipconfig getifaddr en0 || ipconfig getifaddr en1)
	PORT=$((28000 + RANDOM % 1000))
	(cd "$W" && exec python3 -m http.server --bind 0.0.0.0 "$PORT" >/dev/null 2>"$W/listen.out") &
	LISTEN_PID=$!
	sleep 1
	r g_host_listener="0.0.0.0:$PORT lan=$LAN self_check_loopback=$(curl -s -m 3 -o /dev/null -w %{http_code} "http://127.0.0.1:$PORT/") self_check_lan=$(curl -s -m 3 -o /dev/null -w %{http_code} "http://$LAN:$PORT/")"
	acc0=$(grep -c '"GET' "$W/listen.out")
	mark
	probe='curl -s -m 4 -o /dev/null -w "curl_http=%{http_code} " "http://$1:$2/"; nc -z -G 3 -w 3 "$1" "$2"; echo "nc_rc=$?"'
	r g_guest_to_gateway="$(gx "$GW" "$PORT" <<<"$probe")"
	r g_guest_to_gateway_22="$(gx "$GW" 22 <<<"$probe")"
	r g_guest_to_lan="$(gx "$LAN" "$PORT" <<<"$probe")"
	r g_guest_to_lan_22="$(gx "$LAN" 22 <<<"$probe")"
	sleep 1
	r g_listener_requests_during_guest_probes="$(($(grep -c '"GET' "$W/listen.out") - acc0)) (self-checks before: $acc0)"
	r g_shim="$(denies "to host $GW|egress to $LAN ")"
	kill "$LISTEN_PID" 2>/dev/null
	wait "$LISTEN_PID" 2>/dev/null
	LISTEN_PID=
fi

if want h; then
	mkdir -p "$W/www" && echo "hello-from-host-$$" >"$W/www/x"
	port=$((20000 + RANDOM % 8000))
	(cd "$W/www" && exec python3 -m http.server --bind 127.0.0.1 "$port" >/dev/null 2>&1) &
	HTTP_PID=$!
	sleep 1
	r h_remote_forward="$(vm_ssh "$NAME" -o ExitOnForwardFailure=yes -R "127.0.0.1:18080:127.0.0.1:$port" \
		'curl -s --max-time 5 http://127.0.0.1:18080/x || echo CURL_FAILED' 2>&1)" expected="hello-from-host-$$"
	kill "$HTTP_PID" 2>/dev/null
	wait "$HTTP_PID" 2>/dev/null
	HTTP_PID=
fi

if want i; then
	# A one-dependency package resolved with the Command Line Tools' swift:
	# the same git-over-https fetch xcodebuild does in S6.
	mark
	r i_swiftpm="$(gx <<<'set -e; rm -rf ~/s4pkg ~/Library/Caches/org.swift.swiftpm; mkdir -p ~/s4pkg/Sources/P; cd ~/s4pkg
cat >Package.swift <<EOF
// swift-tools-version:5.9
import PackageDescription
let package = Package(name: "P",
  dependencies: [.package(url: "https://github.com/apple/swift-numerics", exact: "1.1.1")],
  targets: [.target(name: "P", dependencies: [.product(name: "RealModule", package: "swift-numerics")])])
EOF
echo "public let p = 1" >Sources/P/P.swift
s=$(date +%s); swift package resolve >/tmp/s4-resolve.log 2>&1; rc=$?; echo "rc=$rc resolve_s=$(( $(date +%s) - s )) $(tail -1 /tmp/s4-resolve.log)"' 2>&1 | tail -1)"
	r i_shim_non_apple="$(denies 'blocked DNS' | tr '|' '\n' | grep -Ev 'apple\.com|icloud|in-addr\.arpa|_dns-sd|mzstatic|aaplimg' | paste -sd'|' -)"
fi

if want j; then
	# Copy the host's own claude binary in over ssh stdin (installing it in the
	# guest would need the installer's domains). No token: once with nothing,
	# once with an obviously fake API key so the client attempts the API.
	CL=$(readlink -f "$(command -v claude)")
	t=$(now)
	vm_ssh "$NAME" 'mkdir -p ~/bin && cat >~/bin/claude && chmod +x ~/bin/claude' <"$CL"
	r j_claude_copy="$(basename "$CL") $(($(stat -f %z "$CL") / 1048576)) MiB in $(since "$t") s"
	# Capture every DNS query the guest makes (allowed or not) alongside the shim log.
	tcpdump_start='sudo -n pkill -f "tcpdump -i en0"; (sudo -n tcpdump -i en0 -n -l dst port 53 >/tmp/s4-dns.txt 2>/dev/null &); sleep 1'
	tcpdump_names='sudo -n pkill -f "tcpdump -i en0"; grep -oE "(A|AAAA|HTTPS)\? [^ ]+" /tmp/s4-dns.txt | sort | uniq -c | grep -Ev "apple\.com|icloud|in-addr|_dns-sd|mzstatic|aaplimg" | sed "s/^ *//" | paste -sd"|" -'
	gx <<<"$tcpdump_start"
	mark
	j() { # label command (run in the guest with nonessential traffic off)
		local label=$1
		shift
		r "j_$label=$(vm_ssh "$NAME" "cd /tmp; env CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 $* </dev/null >/tmp/j.out 2>&1; rc=\$?; head -3 /tmp/j.out | tr '\n' ' '; echo rc=\$rc" 2>&1 | tail -1)"
	}
	j version '~/bin/claude --version'
	j print_no_token 'timeout 60 ~/bin/claude -p hello'
	j print_fake_key 'ANTHROPIC_API_KEY=sk-ant-api03-elfspike-not-a-real-key timeout 60 ~/bin/claude -p hello'
	sleep 2
	r j_shim_dns_denied_non_apple="$(denies 'blocked DNS' | tr '|' '\n' | grep -Ev 'apple\.com|icloud|in-addr\.arpa|_dns-sd|mzstatic|aaplimg' | paste -sd'|' -)"
	r j_shim_other_denies="$(denies 'blocked egress to|non-UDP DNS' | tr '|' '\n' | grep -v '224\.0\.0\.251\|255 \|egress to 17\.' | paste -sd'|' -)"
	r j_guest_tcpdump_names_non_apple="$(gx <<<"$tcpdump_names")"
	# Pass 2: allow what pass 1 was denied (the policy is read once, at shim
	# start, so this is a reboot) and look for anything further.
	found=$(denies 'blocked DNS' | tr '|' '\n' | grep -Ev 'apple\.com|icloud|in-addr\.arpa|_dns-sd|mzstatic|aaplimg' | sed -n 's/.*DNS for "\([^"]*\)".*/\1/p' | sort -u | paste -sd' ' -)
	if [ -n "$found" ]; then
		SPIKE_ALLOW="$SPIKE_ALLOW $found"
		boot
		r j2_allow="$SPIKE_ALLOW"
		gx <<<"$tcpdump_start"
		mark
		j print_fake_key_allowed 'ANTHROPIC_API_KEY=sk-ant-api03-elfspike-not-a-real-key timeout 60 ~/bin/claude -p hello'
		sleep 2
		r j2_shim_dns_denied_non_apple="$(denies 'blocked DNS' | tr '|' '\n' | grep -Ev 'apple\.com|icloud|in-addr\.arpa|_dns-sd|mzstatic|aaplimg' | paste -sd'|' -)"
		r j2_shim_other_denies="$(denies 'blocked egress to|non-UDP DNS' | tr '|' '\n' | grep -v '224\.0\.0\.251\|255 \|egress to 17\.' | paste -sd'|' -)"
		r j2_guest_tcpdump_names_non_apple="$(gx <<<"$tcpdump_names")"
	fi
fi

if want k; then
	# The shim reads the policy once at start and exits non-zero on anything it
	# cannot trust; tart then fails the boot. Foreground tart run, exit code kept.
	vm_running "$NAME" && vm_shutdown "$NAME"
	d=$(vmdir "$NAME")
	printf '{"policy": "restricted", "allow": ["github.com"' >"$W/truncated.json"
	printf '{"policy": "restricted", "alow": ["github.com"]}\n' >"$W/typo-key.json"
	printf '{"policy": "restrict"}\n' >"$W/unknown-policy.json"
	for p in truncated typo-key unknown-policy missing; do
		f=$W/$p.json
		: >"$d/k-$p.log"
		t=$(now)
		PATH="$SPIKE_SHIM_DIR:$PATH" PT_NETFW_POLICY="$f" PT_SHIM_LOG="$d/k-$p.log" PT_NETFW_SUBNET="$SPIKE_SUBNET" \
			tart run --no-graphics --net-softnet "$NAME" </dev/null >"$W/k-$p.out" 2>&1 &
		pid=$!
		while kill -0 "$pid" 2>/dev/null && [ "$(since "$t" | cut -d. -f1)" -lt 60 ]; do sleep 0.2; done
		if kill -0 "$pid" 2>/dev/null; then
			r "k_$p=BOOTED_UNEXPECTEDLY"
			vm_stop "$NAME" 10
			wait "$pid"
		else
			wait "$pid"
			r "k_$p tart_run_rc=$? after_s=$(since "$t") tart_says=$(tr '\n' ' ' <"$W/k-$p.out" | sed "s|$W/||g")"
		fi
	done
	r k_running_after="$(vm_running "$NAME" && echo yes || echo no)"
fi

vm_running "$NAME" && vm_shutdown "$NAME"
spike_images_check
r left_running="$(tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")')"
