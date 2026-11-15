#!/bin/bash
# s10-end-to-end.sh — S10, PERSON-RUN with your own Claude token: one elf-shaped
# session end to end in a guest behind the hardened shim.
#
#   cd spikes/elf-tart-engine/scripts
#   CLAUDE_CODE_OAUTH_TOKEN=<your token> ./s10-end-to-end.sh
#
# (or export it first; `claude setup-token` prints one). What it does:
#   1. clones elfspike-s10 from the base image and boots it under `restricted`
#      with the hardened shim and the S4 allowlist for claude
#      (api.anthropic.com; SPIKE_ALLOW overrides it);
#   2. seeds a small host repo into the guest as a git bundle on ssh stdin (S5);
#   3. copies the host's own `claude` binary in over ssh stdin (S4) and adds an
#      sshd AcceptEnv drop-in (S3) for CLAUDE_CODE_OAUTH_TOKEN;
#   4. runs `claude -p` in a plain `ssh -T` session: the token travels as an SSH
#      env request (SendEnv), with CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1,
#      and `-R` forwards guest 127.0.0.1:18080 to a stub listener on host
#      127.0.0.1. The prompt makes a commit and POSTs its sha to the forward;
#      the stub records the request body;
#   5. collects the guest's commit as a git bundle on ssh stdout, verifies it
#      (S5), and checks it is the commit the stub was told about;
#   6. prints timings, deletes elfspike-s10, and inserts a PASS/FAIL block into
#      ../findings.md under S10.
#
# The token is taken from your environment and nowhere else. It is never put
# on a command line, written to a file, or logged: the script unexports it at
# once, and only the one ssh that runs claude gets it back in its environment.
# The guest that saw it is deleted at the end.
#
# S10_DRY_RUN=1 runs every token-free part instead of claude: it never reads
# CLAUDE_CODE_OAUTH_TOKEN, sends a dummy value by the same env request to prove
# the AcceptEnv path, runs `claude --version`, and makes the commit and the POST
# with git and curl in the same `ssh -T -R` session. S10_FINDINGS=<file> writes
# the result block somewhere else. About 2 minutes either way.
set -uo pipefail

# Take the token out of the exported environment first, so nothing started
# below (tart, the shim, the stub, every other ssh) inherits it.
if [ -n "${S10_DRY_RUN:-}" ]; then
	TOKEN=
else
	TOKEN=${CLAUDE_CODE_OAUTH_TOKEN:-}
	[ -n "$TOKEN" ] || { echo "s10: set CLAUDE_CODE_OAUTH_TOKEN (yours) in the environment, or S10_DRY_RUN=1" >&2; exit 2; }
fi
unset CLAUDE_CODE_OAUTH_TOKEN

. "$(dirname "$0")/lib.sh"

NAME=elfspike-s10
SPIKE_ALLOW=${SPIKE_ALLOW:-api.anthropic.com}
GUEST_PORT=18080
DEST=elf/repo # relative to the guest home, where ssh starts
FINDINGS=${S10_FINDINGS:-$(cd "$(dirname "$0")/.." && pwd)/findings.md}
ANCHOR='<!-- s10-end-to-end.sh inserts its result above this line -->'
grep -qF "$ANCHOR" "$FINDINGS" || die "no S10 anchor in $FINDINGS"
CL=$(readlink -f "$(command -v claude)") || die "no claude on the host PATH to copy into the guest"

W=$(mktemp -d "${TMPDIR:-/tmp}/s10.XXXXXX")
LOG=$(vm_shim_log "$NAME")
created=
cleanup() {
	[ -n "${STUB_PID:-}" ] && { kill "$STUB_PID" 2>/dev/null; wait "$STUB_PID" 2>/dev/null; }
	[ -n "$created" ] && vm_delete "$NAME" 2>/dev/null
	rm -rf "$W"
}
trap cleanup EXIT
note() { echo "- $*" >>"$W/notes"; log "$*"; }
verified() { git -C "$W/src" bundle verify "$1" 2>&1 | grep 'is okay' >/dev/null && echo okay || echo NOT okay; }
FAILS=
fail() { FAILS="$FAILS${FAILS:+; }$*"; note "FAIL: $*"; }
T_ALL=$(now)

# --- host side: a small repo to seed, and the stub listener ----------------------
git init -q -b main "$W/src"
echo "seeded from the host for S10" >"$W/src/README"
git -C "$W/src" add README
git -C "$W/src" -c user.name=host -c user.email=host@spike commit -q -m "host: seed"
SEED=$(git -C "$W/src" rev-parse main)

# The stub records each request body; elf's real tracker listener is out of scope.
cat >"$W/stub.py" <<'EOF'
import http.server, sys
out = sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        with open(out, "ab") as f:
            f.write(b"%s %s\n" % (self.path.encode(), body))
        self.send_response(200); self.end_headers(); self.wfile.write(b"recorded\n")
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
EOF
PORT=$((20000 + RANDOM % 10000))
python3 -I "$W/stub.py" "$PORT" "$W/posted" &
STUB_PID=$!

# --- boot ---------------------------------------------------------------------
vm_delete "$NAME" 2>/dev/null # a leftover from an interrupted run of this script
t=$(now)
vm_clone "$NAME" && created=1 || die "clone failed"
spike_images_check
T_CLONE=$(since "$t")
t=$(now)
vm_start "$NAME"
vm_wait_ssh "$NAME" 300 || die "no sshd: $(tail -2 "$(vmdir "$NAME")/tart-run.log" | tr '\n' ' ')"
T_BOOT=$(since "$t")
vm_authorize "$NAME" || die "cannot install the spike key"
note "boot: clone ${T_CLONE} s, start to sshd ${T_BOOT} s, guest $VM_IP, policy restricted allow=[$SPIKE_ALLOW], shim $(grep -m1 'filter:' "$LOG" | sed 's/.*filter: //')"

# --- seed, claude binary, AcceptEnv -------------------------------------------
t=$(now)
vm_seed_repo "$NAME" "$W/src" "$DEST" || die "seed failed"
vm_ssh "$NAME" "git -C $DEST config user.name guest && git -C $DEST config user.email guest@spike"
T_SEED=$(since "$t")
[ "$(vm_ssh "$NAME" "git -C $DEST rev-parse main")" = "$SEED" ] || fail "seeded tip differs from the host's"
note "seed: ${T_SEED} s (bundle on ssh stdin; guest main = host main $(git -C "$W/src" rev-parse --short main), no remote)"
t=$(now)
vm_ssh "$NAME" 'mkdir -p ~/bin && cat >~/bin/claude && chmod +x ~/bin/claude' <"$CL"
vm_ssh "$NAME" 'sudo -n sh -c "printf \"AcceptEnv CLAUDE_CODE_OAUTH_TOKEN\n\" >/etc/ssh/sshd_config.d/050-elf-spike.conf"'
note "claude in guest: $(vm_ssh "$NAME" '~/bin/claude --version') (host binary, $(($(stat -f %z "$CL") / 1048576)) MiB, copied in $(since "$t") s); sshd: $(vm_ssh "$NAME" 'sudo -n sshd -T 2>/dev/null | grep -i "^acceptenv" | paste -sd" " -')"

# --- the session: one ssh -T, token by env request, -R to the stub -------------
# The remote side checks the variable arrived before anything else (S3 a: the
# client cannot see a refused env request), then runs the work.
FWD=(-o ExitOnForwardFailure=yes -R "127.0.0.1:$GUEST_PORT:127.0.0.1:$PORT" -o SendEnv=CLAUDE_CODE_OAUTH_TOKEN)
GUARD='[ -n "${CLAUDE_CODE_OAUTH_TOKEN:-}" ] || { echo "no CLAUDE_CODE_OAUTH_TOKEN in the guest"; exit 97; }'
MARK=$(wc -l <"$LOG" | tr -d ' ')
t=$(now)
if [ -n "${S10_DRY_RUN:-}" ]; then
	DUMMY=elfspike-dry-run-not-a-token-$$
	CLAUDE_CODE_OAUTH_TOKEN=$DUMMY vm_ssh "$NAME" "${FWD[@]}" "$GUARD
		cd $DEST || exit 1
		echo \"env_sha=\$(printf %s \"\$CLAUDE_CODE_OAUTH_TOKEN\" | shasum -a 256 | cut -c1-12)\"
		echo 'written by the dry run in the guest' >s10.txt && git add s10.txt &&
			git commit -q -m 's10: dry-run commit in the guest' &&
			curl -sS --max-time 10 -X POST --data-binary \"commit=\$(git rev-parse HEAD)\" http://127.0.0.1:$GUEST_PORT/s10" \
		</dev/null >"$W/session.out" 2>&1
	rc=$?
	T_SESSION=$(since "$t")
	want=$(printf %s "$DUMMY" | shasum -a 256 | cut -c1-12)
	got=$(sed -n 's/^env_sha=//p' "$W/session.out")
	[ "$got" = "$want" ] || fail "dummy token did not arrive by env request (want $want, got ${got:-nothing})"
	note "session (dry run, git + curl in place of claude): rc $rc in ${T_SESSION} s; dummy CLAUDE_CODE_OAUTH_TOKEN by SendEnv arrived intact: $([ "$got" = "$want" ] && echo yes || echo NO); curl through -R: $(grep -v '^env_sha=' "$W/session.out" | tr '\n' ' ')"
else
	PROMPT="You are in a git repository (the current directory). Do exactly this, nothing else:
1. Create a file named s10.txt containing the single line: written by claude in the guest
2. git add s10.txt and commit it with the message: s10: commit made by claude in the guest
3. Run: curl -sS --max-time 10 -X POST --data-binary \"commit=\$(git rev-parse HEAD)\" http://127.0.0.1:$GUEST_PORT/s10
Then reply with the one word DONE."
	printf '%s' "$PROMPT" >"$W/prompt"
	# The prompt crosses on stdin (S3 c: never argv for payloads).
	CLAUDE_CODE_OAUTH_TOKEN=$TOKEN vm_ssh "$NAME" "${FWD[@]}" "$GUARD
		cd $DEST || exit 1
		CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 timeout 300 ~/bin/claude -p --output-format json \
			--max-turns 10 --dangerously-skip-permissions" \
		<"$W/prompt" >"$W/session.out" 2>"$W/session.err"
	rc=$?
	T_SESSION=$(since "$t")
	if jq -e . "$W/session.out" >/dev/null 2>&1; then
		summary=$(jq -r '"is_error=\(.is_error) turns=\(.num_turns) duration_ms=\(.duration_ms) api_ms=\(.duration_api_ms) cost_usd=\(.total_cost_usd) result=\((.result // "") | gsub("\n"; " ") | .[0:120])"' "$W/session.out")
	else
		summary="output: $(head -c 300 "$W/session.out" "$W/session.err" | tr '\n' ' ')"
	fi
	[ "$rc" -eq 0 ] || fail "claude session rc $rc (124 = timed out, 97 = token not delivered)"
	note "session (claude -p, token by SendEnv, nonessential traffic off): rc $rc in ${T_SESSION} s; $summary"
	note "keychain prompt in the guest (SecurityAgent running): $(vm_ssh "$NAME" 'pgrep -q SecurityAgent && echo YES || echo no')"
fi
sleep 1
note "stub on host 127.0.0.1:$PORT recorded: $( [ -s "$W/posted" ] && tr '\n' ' ' <"$W/posted" || echo nothing)"
note "shim DENYs during the session, Apple's own names and addresses excluded: [$(tail -n +$((MARK + 1)) "$LOG" | grep DENY | sed 's/^[0-9:.]* \[[0-9]*\] //' |
	grep -Ev 'apple\.com|icloud|in-addr\.arpa|_dns-sd|mzstatic|aaplimg|224\.0\.0\.251|255 |egress to 17\.|IPv6' | sort | uniq -c | sed 's/^ *//' | paste -sd'|' -)]"

# --- collect -------------------------------------------------------------------
t=$(now)
if vm_collect_repo "$NAME" "$DEST" "$W/src" "$W/out.bundle"; then
	T_COLLECT=$(since "$t")
	TIP=$(git -C "$W/src" rev-parse "refs/guest/$NAME/main")
	note "collect: ${T_COLLECT} s, bundle verify: $(verified "$W/out.bundle"), $(stat -f %z "$W/out.bundle") bytes; host refs/guest/$NAME/main = $(git -C "$W/src" log -1 --format='%h %s' "$TIP"), parent is the seed: $([ "$(git -C "$W/src" rev-parse "$TIP^")" = "$SEED" ] && echo yes || echo NO)"
	[ "$TIP" = "$(vm_ssh "$NAME" "git -C $DEST rev-parse main")" ] || fail "collected tip differs from the guest's main"
	grep -q "^/s10 commit=$TIP\$" "$W/posted" 2>/dev/null || fail "the stub was not told the collected commit ($TIP)"
else
	fail "collect: nothing came out of the guest (no new commit, or the bundle did not verify)"
fi

# --- tear down -------------------------------------------------------------------
t=$(now)
vm_shutdown "$NAME"
vm_delete "$NAME" && created=
spike_images_check
note "teardown: shutdown + delete $(since "$t") s; running VMs now: [$(tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")')]; total $(since "$T_ALL") s"

if [ -n "$FAILS" ]; then
	VERDICT="FAIL ($FAILS)"
elif [ -n "${S10_DRY_RUN:-}" ]; then
	VERDICT="token-free parts PASS; claude step pending: person-run"
else
	VERDICT=PASS
fi
MODE=$([ -n "${S10_DRY_RUN:-}" ] && echo "dry run, no token" || echo "person-run with a real token")
{
	echo "**Run $(date '+%Y-%m-%d %H:%M') ($MODE): $VERDICT.**"
	echo
	cat "$W/notes"
	echo
} >"$W/block"
awk -v anchor="$ANCHOR" -v block="$W/block" '$0 == anchor { while ((getline l < block) > 0) print l } { print }' \
	"$FINDINGS" >"$W/findings" && cat "$W/findings" >"$FINDINGS"
cat "$W/block"
log "S10: $VERDICT — written to $FINDINGS"
[ -z "$FAILS" ]
