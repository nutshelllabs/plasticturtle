#!/bin/bash
# s6-xcode.sh — S6: build and test ../sample-app with xcodebuild in Xcode-image
# guests, timed, under the restricted policy and hardened shim.
#
#   warm   clone the Xcode image -> elfspike-s6warm; boot with an EMPTY
#          allowlist and show the SwiftPM resolve fails; reboot with
#          SPIKE_ALLOW (default github.com); push the app by git bundle; time
#          the cold resolve, build and test; graceful stop. The stopped clone is
#          the "warmed image".
#   run    clone elfspike-s6warm -> elfspike-s6run; time a warm rebuild at the
#          same path, an incremental one, then the gate measurement: for each
#          variant, two commits, each `git worktree add --detach` at
#          ~/elf/gate/<variant>-<sha>, a path that has never existed.
#
# Usage: s6-xcode.sh [warm] [run] [clean]   (default: warm run clean)
#   S6_VARIANTS  which gate variants to run (default: all, see VARIANTS below)
#   S6_KEEP=1    keep elfspike-s6warm at the end
# Prints "RESULT ..." lines; full xcodebuild logs go to $SPIKE_STATE/logs/.
# Long: run it in the background and tail its output.
set -uo pipefail
. "$(dirname "$0")/lib.sh"

APP_SRC=$(cd "$(dirname "$0")/../sample-app" && pwd)
WARM=elfspike-s6warm
RUN=elfspike-s6run
: "${S6_ALLOW:=github.com}"
PROJ=ElfSample.xcodeproj
SCHEME=ElfSample
LOGS=$SPIKE_STATE/logs/s6-$(date +%Y%m%d-%H%M%S)
mkdir -p "$LOGS"
W=$(mktemp -d "${TMPDIR:-/tmp}/s6.XXXXXX")
r() { echo "RESULT $*"; }
trap 'rm -rf "$W"; for v in "$WARM" "$RUN"; do vm_running "$v" && vm_stop "$v" 0; done' EXIT

# Gate variants: name and extra xcodebuild arguments. @WT@ is the worktree.
VARIANTS="default in-tree-dd fixed-dd shared-spm caching caching-prefix"
variant_args() {
	case $1 in
	default) ;; # DerivedData under ~/Library/Developer/Xcode/DerivedData, one dir per path
	in-tree-dd) echo "-derivedDataPath @WT@/.dd" ;; # what a naive gate does
	fixed-dd) echo "-derivedDataPath \$HOME/elf/dd" ;; # one DerivedData for every worktree
	shared-spm) echo "-clonedSourcePackagesDirPath \$HOME/elf/spm" ;;
	caching) echo "COMPILATION_CACHE_ENABLE_CACHING=YES COMPILATION_CACHE_CAS_PATH=\$HOME/elf/cas-plain COMPILATION_CACHE_ENABLE_DIAGNOSTIC_REMARKS=YES" ;;
	caching-prefix) echo "COMPILATION_CACHE_ENABLE_CACHING=YES COMPILATION_CACHE_CAS_PATH=\$HOME/elf/cas-prefix SWIFT_ENABLE_PREFIX_MAPPING=YES CLANG_ENABLE_PREFIX_MAPPING=YES COMPILATION_CACHE_ENABLE_DIAGNOSTIC_REMARKS=YES" ;;
	*) die "unknown variant $1" ;;
	esac
}

disk_guard() {
	local free_gb=$(($(data_free_kb) / 1048576))
	r host_free_gb=$free_gb at="$1"
	[ "$free_gb" -ge 13 ] || die "host free space ${free_gb} GiB < 13 GiB; stopping before elf's disk guard trips"
}

# xb VM DIR LABEL [EXTRA...] — timed `xcodebuild build-for-testing` then
# `test-without-building` in DIR on the guest; RESULT line with both times.
xb() {
	local vm=$1 dir=$2 label=$3 extra
	shift 3
	extra=$(echo "$*" | sed "s|@WT@|$dir|g")
	vm_ssh "$vm" "cd $dir || exit 9
		t() { perl -MTime::HiRes=time -e 'printf \"%.1f\", time'; }
		x() { xcodebuild \"\$@\" -project $PROJ -scheme $SCHEME -destination platform=macOS $extra; }
		a=\$(t); x build-for-testing >\$TMPDIR/xb-build.log 2>&1; rb=\$?; b=\$(t)
		x test-without-building >\$TMPDIR/xb-test.log 2>&1; rt=\$?; c=\$(t)
		cat \$TMPDIR/xb-build.log \$TMPDIR/xb-test.log
		echo ELFSPIKE build_s=\$(echo \"\$b - \$a\" | bc) test_s=\$(echo \"\$c - \$b\" | bc) build_rc=\$rb test_rc=\$rt \
			tests=\$(grep -c \"Test Case .* passed\" \$TMPDIR/xb-test.log) failed=\$(grep -c \"Test Case .* failed\" \$TMPDIR/xb-test.log)" \
		>"$LOGS/$label.log" 2>&1
	r "$label" "$(grep '^ELFSPIKE' "$LOGS/$label.log" | sed 's/^ELFSPIKE //')" \
		swift_compiles="$(grep -c '^SwiftCompile ' "$LOGS/$label.log")" \
		module_builds="$(grep -cE '^(SwiftExplicitDependency|PrecompileModule|CompileModuleFromInterface)' "$LOGS/$label.log")" \
		cache_hits="$(grep -ciE 'replay cache hit|^ *(note: )?Cache hit' "$LOGS/$label.log")" \
		cache_misses="$(grep -ciE 'replay cache miss|^ *(note: )?Cache miss' "$LOGS/$label.log")"
}

# commit_change N — bump Geometry.revision in the host repo, commit, print sha.
commit_change() {
	perl -pi -e "s/static let revision = .*/static let revision = $1/" "$W/repo/Shared/Geometry.swift"
	git -C "$W/repo" -c user.name=spike -c user.email=spike@invalid commit -qam "gate change $1"
	git -C "$W/repo" rev-parse HEAD
}

host_repo() {
	rm -rf "$W/repo"
	cp -R "$APP_SRC" "$W/repo"
	git -C "$W/repo" init -q -b main
	git -C "$W/repo" add -A
	git -C "$W/repo" -c user.name=spike -c user.email=spike@invalid commit -qm "sample app"
}

phase_warm() {
	disk_guard warm-start
	vm_running "$WARM" && die "$WARM already running"
	tart list --source local --format json | jq -e --arg n "$WARM" 'any(.[]; .Name == $n)' >/dev/null && vm_delete "$WARM"
	vm_clone "$WARM" "$SPIKE_XCODE_IMAGE"
	spike_images_check
	host_repo

	# 1. Empty allowlist: the resolve must fail, and say why.
	SPIKE_ALLOW="" vm_start "$WARM"
	vm_wait_ssh "$WARM" 400 || die "no sshd"
	vm_authorize "$WARM" || die "cannot install key"
	r xcode="$(vm_ssh "$WARM" 'xcodebuild -version | paste -sd" " -')" guest="$(vm_ssh "$WARM" 'sw_vers -productVersion')"
	vm_push_repo "$WARM" "$W/repo" elf/repo
	r empty_allowlist_resolve="$(vm_ssh "$WARM" "cd elf/repo && xcodebuild -resolvePackageDependencies -project $PROJ -scheme $SCHEME 2>&1 | grep -m1 'error:'; git ls-remote https://github.com/apple/swift-numerics 2>&1 | head -1")"
	vm_shutdown "$WARM"

	# 2. Allowlist S6_ALLOW: cold resolve, build, test.
	SPIKE_ALLOW="$S6_ALLOW" vm_start "$WARM"
	vm_wait_ssh "$WARM" 400 || die "no sshd"
	r allowlist="$(cat "$(vmdir "$WARM")/netfw-policy.json" | tr -d '\n ')"
	vm_ssh "$WARM" 'rm -rf ~/Library/Caches/org.swift.swiftpm ~/Library/Developer/Xcode/DerivedData'
	t=$(now)
	vm_ssh "$WARM" "cd elf/repo && xcodebuild -resolvePackageDependencies -project $PROJ -scheme $SCHEME" >"$LOGS/cold-resolve.log" 2>&1
	rc=$?
	r cold_resolve_s="$(since "$t")" rc=$rc resolved="$(grep -m1 'swift-numerics:' "$LOGS/cold-resolve.log")"
	xb "$WARM" elf/repo cold
	r signature="$(vm_ssh "$WARM" 'codesign -dv ~/Library/Developer/Xcode/DerivedData/ElfSample-*/Build/Products/Debug/ElfSample.app 2>&1 | grep -E "^Signature|TeamIdentifier|flags" | paste -sd" " -; codesign --verify --strict ~/Library/Developer/Xcode/DerivedData/ElfSample-*/Build/Products/Debug/ElfSample.app && echo verify-ok')"
	r tart_run="$(ps -axo command= | grep "[t]art run .*$WARM")"
	r dd_sizes="$(vm_ssh "$WARM" 'du -sh ~/Library/Developer/Xcode/DerivedData/* ~/Library/Caches/org.swift.swiftpm 2>/dev/null | awk "{print \$2\"=\"\$1}" | sed "s|.*/||" | paste -sd" " -')"
	t=$(now); vm_shutdown "$WARM"; r warm_graceful_stop_s="$(since "$t")"
	disk_guard warm-done
}

phase_run() {
	local v n=0 sha wt extra
	disk_guard run-start
	[ -d "$W/repo/.git" ] || host_repo
	tart list --source local --format json | jq -e --arg n "$RUN" 'any(.[]; .Name == $n)' >/dev/null && vm_delete "$RUN"
	vm_clone "$RUN" "$WARM"
	spike_images_check
	SPIKE_ALLOW="$S6_ALLOW" vm_start "$RUN"
	vm_wait_ssh "$RUN" 400 || die "no sshd"
	vm_authorize "$RUN" || die "cannot install key"

	# Warm: same path, nothing changed; then one change at the same path.
	xb "$RUN" elf/repo warm-same-path-nochange
	n=$((n + 1)); sha=$(commit_change $n)
	vm_push_repo "$RUN" "$W/repo" elf/repo
	vm_ssh "$RUN" "cd elf/repo && git checkout -q --detach $sha"
	xb "$RUN" elf/repo warm-same-path-change

	# The gate measurement: a fresh worktree at a never-used path per commit.
	for v in ${S6_VARIANTS:-$VARIANTS}; do
		extra=$(variant_args "$v")
		for i in 1 2; do
			n=$((n + 1)); sha=$(commit_change $n)
			vm_push_repo "$RUN" "$W/repo" elf/repo
			wt=\$HOME/elf/gate/$v-$sha # expanded on the guest
			vm_ssh "$RUN" "test ! -e $wt && git -C elf/repo worktree add -q --detach $wt $sha" || die "worktree add $wt"
			xb "$RUN" "$wt" "gate-$v-commit$i" $extra
		done
		disk_guard "after-$v"
	done
	r guest_disk_used="$(vm_ssh "$RUN" 'du -sh ~/Library/Developer/Xcode/DerivedData ~/elf 2>/dev/null | awk "{print \$2\"=\"\$1}" | paste -sd" " -')"
	vm_shutdown "$RUN"
	vm_delete "$RUN"
}

phase_clean() {
	vm_running "$RUN" && vm_stop "$RUN" 0
	tart list --source local --format json | jq -e --arg n "$RUN" 'any(.[]; .Name == $n)' >/dev/null && vm_delete "$RUN"
	if [ -z "${S6_KEEP:-}" ]; then
		tart list --source local --format json | jq -e --arg n "$WARM" 'any(.[]; .Name == $n)' >/dev/null && vm_delete "$WARM"
	fi
	spike_images_check
	r left_running="$(tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")')"
	disk_guard clean
}

r logs="$LOGS"
for p in ${*:-warm run clean}; do "phase_$p"; done
