#!/bin/bash
# s5-bundle.sh — S5: code crosses as git bundles over ssh stdin/stdout.
#
# Builds a ~50 MB host repo (incompressible blobs), seeds it into a guest with
# vm_seed_repo (bundle on ssh stdin -> file -> repo with no remote), makes new
# commits in the guest, and brings them out with vm_collect_repo (`git bundle
# create -` on ssh stdout -> `git bundle verify` + fetch on the host). Timed.
#
# Usage: s5-bundle.sh   (creates and deletes elfspike-s5)
set -uo pipefail
. "$(dirname "$0")/lib.sh"

NAME=elfspike-s5
r() { echo "RESULT $*"; }
W=$(mktemp -d "${TMPDIR:-/tmp}/s5.XXXXXX")
trap 'vm_delete "$NAME" 2>/dev/null; rm -rf "$W"' EXIT
SRC=$W/src
DEST=elf/repo # relative to the guest home, where ssh starts

# Host repo: 10 commits of 5 MiB random data, plus a second branch.
t=$(now)
git init -q -b main "$SRC"
for i in $(seq 10); do
	head -c 5242880 /dev/urandom >"$SRC/blob$i"
	git -C "$SRC" add "blob$i"
	git -C "$SRC" -c user.name=host -c user.email=host@spike commit -q -m "host $i"
done
git -C "$SRC" branch side HEAD~3
r host_repo="commits=$(git -C "$SRC" rev-list --count main) build_s=$(since "$t")"
t=$(now)
git -C "$SRC" bundle create -q "$W/probe.bundle" --branches
r bundle_size_mib="$(($(stat -f %z "$W/probe.bundle") / 1048576)) create_s=$(since "$t")"

vm_clone "$NAME"
vm_start "$NAME"
vm_wait_ssh "$NAME" 300 || die "no sshd"
vm_authorize "$NAME" || die "cannot install key"
spike_images_check
r guest_git="$(vm_ssh "$NAME" 'git --version')" host_git="$(git --version)"

# --- in ---------------------------------------------------------------------
t=$(now)
vm_seed_repo "$NAME" "$SRC" "$DEST" || die "seed failed"
r seed_s="$(since "$t")"
r seed_guest_state="$(vm_ssh "$NAME" bash -s -- "$DEST" <<'EOF'
cd "$1" || exit 1
echo "branches=$(git branch --format='%(refname:short)' | paste -sd, -)" \
	"checked_out=$(git symbolic-ref --short HEAD)" \
	"remotes=[$(git remote | paste -sd, -)]" \
	"remote_config=[$(git config --get-regexp '^remote\.' | paste -sd, -)]" \
	"seed_refs=$(git for-each-ref --format='%(refname)' refs/elf/seed | paste -sd, -)" \
	"fsck=$(git fsck --no-progress 2>&1 | wc -l | tr -d ' ')_lines" \
	"leftover_bundles=$(ls /tmp/elfspike-seed.* 2>/dev/null | wc -l | tr -d ' ')"
EOF
)"
r seed_matches_host="$([ "$(vm_ssh "$NAME" "git -C $DEST rev-parse main side")" = "$(git -C "$SRC" rev-parse main side)" ] && echo yes || echo NO)"

# Nothing new yet: collect must refuse, not write an empty bundle.
vm_collect_repo "$NAME" "$DEST" "$SRC" "$W/empty.bundle" 2>"$W/empty.err"
r collect_with_nothing_new="rc=$? out_exists=$([ -e "$W/empty.bundle" ] && echo yes || echo no) stderr=$(tr '\n' ' ' <"$W/empty.err")"

# --- guest work ---------------------------------------------------------------
vm_ssh "$NAME" "set -e; cd $DEST; c() { git -c user.name=guest -c user.email=guest@spike commit -q -m \"\$1\"; }
	echo one >g1; git add g1; c 'guest 1'
	head -c 1048576 /dev/urandom >g2; git add g2; c 'guest 2 (1 MiB)'
	git checkout -q -b feature; echo f >f1; git add f1; c 'guest feature'
	git checkout -q side; echo s >s1; git add s1; c 'guest on side'"

# --- out --------------------------------------------------------------------
t=$(now)
vm_collect_repo "$NAME" "$DEST" "$SRC" "$W/out.bundle"
rc=$?
r collect_s="$(since "$t")" rc=$rc size_kib=$(($(stat -f %z "$W/out.bundle" 2>/dev/null || echo 0) / 1024))
r collect_verify="$(git -C "$SRC" bundle verify "$W/out.bundle" 2>&1 | tr '\n' ' ')"
r collect_bundle_refs="$(git bundle list-heads "$W/out.bundle" | awk '{print $2}' | paste -sd, -)"
r collect_host_refs="$(git -C "$SRC" for-each-ref --format='%(refname) %(subject)' "refs/guest/$NAME" | paste -sd'|' -)"
r collect_matches_guest="$([ "$(vm_ssh "$NAME" "git -C $DEST rev-parse main feature side")" = "$(git -C "$SRC" rev-parse "refs/guest/$NAME/main" "refs/guest/$NAME/feature" "refs/guest/$NAME/side")" ] && echo yes || echo NO)"
# A bundle is useless without its prerequisites: verify in an empty repo.
git init -q "$W/empty"
r verify_without_prereqs="$(git -C "$W/empty" bundle verify "$W/out.bundle" 2>&1 | head -2 | tr '\n' ' ')"

# --- in again: the host's next commit reaches the guest --------------------
echo next >"$SRC/next"
git -C "$SRC" add next
git -C "$SRC" -c user.name=host -c user.email=host@spike commit -q -m "host 11"
t=$(now)
vm_seed_repo "$NAME" "$SRC" "$DEST"
rc=$?
r reseed_s="$(since "$t") rc=$rc"
r reseed_guest="seed_main=$(vm_ssh "$NAME" "git -C $DEST log -1 --format=%s refs/elf/seed/main") guest_main=$(vm_ssh "$NAME" "git -C $DEST log -1 --format=%s main")"

vm_shutdown "$NAME"
vm_delete "$NAME"
trap 'rm -rf "$W"' EXIT
spike_images_check
r left_running="$(tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")')"
