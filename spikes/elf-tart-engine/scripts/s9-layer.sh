#!/bin/bash
# s9-layer.sh — S9: build an image layer by script, then show what survives a
# clone of it, and drive the GUI session headless.
#
#   layer  clone PARENT -> elfspike-s9layer, boot, run s9-provision.sh over
#          ssh stdin, graceful stop. The stopped VM is the layer.
#   child  clone elfspike-s9layer -> elfspike-s9child, boot (--no-graphics),
#          check the provisioned files, defaults, TCC grants and Xcode's
#          first-launch state; launch an app in the logged-in GUI session from
#          ssh and screencapture it from ssh; copy the capture to the host.
#
# Usage: s9-layer.sh [layer] [child] [clean]   (default: all three)
#   S9_PARENT  image to layer on (default: the Xcode image, so Xcode's
#              first-launch state is part of what is checked)
#   S9_OUT     where the capture is written (default: ../s9-screencapture.jpg)
set -uo pipefail
. "$(dirname "$0")/lib.sh"

: "${S9_PARENT:=$SPIKE_XCODE_IMAGE}"
: "${S9_OUT:=$(cd "$(dirname "$0")/.." && pwd)/s9-screencapture.jpg}"
LAYER=elfspike-s9layer
CHILD=elfspike-s9child
PROVISION=$(dirname "$0")/s9-provision.sh
r() { echo "RESULT $*"; }
W=$(mktemp -d "${TMPDIR:-/tmp}/s9.XXXXXX")
trap 'rm -rf "$W"' EXIT
exists() { tart list --source local --format json | jq -e --arg n "$1" 'any(.[]; .Name == $n)' >/dev/null; }

# state VM — one line per thing a layer should carry.
state() {
	vm_ssh "$1" 'TCC="/Library/Application Support/com.apple.TCC/TCC.db"
		echo "version_file: $(cat /usr/local/elf-layer/VERSION 2>/dev/null | paste -sd" " - || echo MISSING)"
		echo "user_marker: $(cat ~/elf-layer/marker 2>/dev/null || echo MISSING)"
		echo "defaults: $(defaults read dev.elf.spike.layer id 2>/dev/null || echo MISSING)"
		echo "tcc_system_rows: $(sudo -n sqlite3 "$TCC" "select count(*) from access")"
		echo "tcc_screencapture: $(sudo -n sqlite3 "$TCC" "select client||\"=\"||auth_value from access where service=\"kTCCServiceScreenCapture\"" | paste -sd" " -)"
		echo "tcc_accessibility: $(sudo -n sqlite3 "$TCC" "select client||\"=\"||auth_value from access where service=\"kTCCServiceAccessibility\"" | paste -sd" " -)"
		echo "tcc_user_rows: $(sudo -n sqlite3 ~/Library/Application\ Support/com.apple.TCC/TCC.db "select count(*) from access" 2>&1)"
		echo "tcc_system_sha: $(sudo -n sqlite3 "$TCC" "select service,client,auth_value from access order by 1,2" | shasum | cut -c1-12)"
		if command -v xcodebuild >/dev/null && xcode-select -p | grep -q Xcode; then
			xcodebuild -checkFirstLaunchStatus; echo "xcode_first_launch_needed: $([ $? -eq 0 ] && echo no || echo YES)"
			echo "xcode_license: $(defaults read /Library/Preferences/com.apple.dt.Xcode IDEXcodeVersionForAgreedToGMLicense 2>/dev/null || echo none)"
		fi
		echo "console_user: $(stat -f%Su /dev/console)"
		echo "sip: $(csrutil status | sed "s/.*status: //")"'
}

# dark BMP — sample the pixels: fraction near-black and distinct colours.
dark() {
	python3 -I - "$1" <<'EOF'
import struct, sys
b = open(sys.argv[1], 'rb').read()
off = struct.unpack_from('<I', b, 10)[0]
w, h = struct.unpack_from('<ii', b, 18)
bpp = struct.unpack_from('<H', b, 28)[0] // 8
px = b[off:]
n = len(px) // bpp
step = max(1, n // 200000)
cols, black, tot = set(), 0, 0
for i in range(0, n, step):
    p = px[i * bpp:i * bpp + 3]
    tot += 1
    black += (max(p) < 16)
    cols.add(p)
print(f"sampled={tot} black_fraction={black / tot:.3f} distinct_colors={len(cols)}")
EOF
}

phase_layer() {
	exists "$LAYER" && vm_delete "$LAYER"
	t=$(now); vm_clone "$LAYER" "$S9_PARENT"; r layer_clone_s="$(since "$t")" parent="$S9_PARENT"
	spike_images_check
	vm_start "$LAYER"
	vm_wait_ssh "$LAYER" 400 || die "no sshd"
	vm_authorize "$LAYER" || die "cannot install key"
	state "$LAYER" | sed 's/^/RESULT parent_before /'
	t=$(now)
	vm_ssh "$LAYER" "LAYER_ID=$LAYER bash -s" <"$PROVISION" >"$W/provision.out" 2>&1
	rc=$?
	sed 's/^/RESULT provision: /' "$W/provision.out"
	r provision_s="$(since "$t")" rc=$rc
	state "$LAYER" | sed 's/^/RESULT layer_after /'
	t=$(now); vm_shutdown "$LAYER"; r layer_graceful_stop_s="$(since "$t")"
}

phase_child() {
	exists "$CHILD" && vm_delete "$CHILD"
	t=$(now); vm_clone "$CHILD" "$LAYER"; r child_clone_s="$(since "$t")"
	spike_images_check
	t=$(now); vm_start "$CHILD"
	vm_wait_ssh "$CHILD" 400 || die "no sshd"
	r child_boot_s="$(since "$t")" tart_run="$(ps -axo command= | grep "[t]art run .*$CHILD")"
	vm_authorize "$CHILD" || die "cannot install key"
	state "$CHILD" | sed 's/^/RESULT child /'

	# sshd answers before the GUI login has finished drawing: a capture taken
	# at sshd-up can be the boot progress screen. Record one such early
	# capture's darkness, then wait for the console user's Dock, Finder and
	# SystemUIServer before launching anything.
	vm_ssh "$CHILD" 'screencapture -x /tmp/elfspike-early.png 2>&1; cat /tmp/elfspike-early.png' >"$W/early.png" 2>/dev/null
	sips -s format bmp "$W/early.png" --out "$W/early.bmp" >/dev/null 2>&1
	r capture_at_sshd_up="$(dark "$W/early.bmp")"
	r gui_ready_s="$(vm_ssh "$CHILD" 't0=$(date +%s); until pgrep -xu admin Dock >/dev/null && pgrep -xu admin Finder >/dev/null && pgrep -xu admin SystemUIServer >/dev/null; do [ $(($(date +%s) - t0)) -ge 120 ] && { echo TIMEOUT; exit 1; }; sleep 0.5; done; sleep 3; echo "$(($(date +%s) - t0)) (after sshd-up, incl. 3 s settle)"')"

	# GUI: launch an app in the console user's session from ssh, then capture.
	r gui_open="$(vm_ssh "$CHILD" 'open -a Calculator && sleep 4 && pgrep -x Calculator >/dev/null && echo "Calculator running pid $(pgrep -x Calculator)"; launchctl print gui/$(id -u) >/dev/null 2>&1 && echo "gui/$(id -u) domain present"' 2>&1 | paste -sd' ' -)"
	r screencapture="$(vm_ssh "$CHILD" 'rm -f /tmp/elfspike-cap.png; screencapture -x /tmp/elfspike-cap.png; echo rc=$?; ls -l /tmp/elfspike-cap.png 2>&1 | awk "{print \$5}"' 2>&1 | paste -sd' ' -)"
	vm_ssh "$CHILD" 'cat /tmp/elfspike-cap.png' >"$W/cap.png"
	r capture_info="$(sips -g pixelWidth -g pixelHeight "$W/cap.png" 2>/dev/null | awk 'NR>1{print $2}' | paste -sd'x' -)"
	sips -s format bmp "$W/cap.png" --out "$W/cap.bmp" >/dev/null 2>&1
	r capture_pixels="$(dark "$W/cap.bmp")"
	sips -Z 480 -s format jpeg -s formatOptions 60 "$W/cap.png" --out "$S9_OUT" >/dev/null 2>&1 && r capture_saved="$S9_OUT" bytes="$(wc -c <"$S9_OUT" | tr -d ' ')"
	vm_ssh "$CHILD" 'pkill -x Calculator' || true
	t=$(now); vm_shutdown "$CHILD"; r child_graceful_stop_s="$(since "$t")"
}

phase_clean() {
	local n
	for n in "$CHILD" "$LAYER"; do exists "$n" && vm_delete "$n"; done
	spike_images_check
	r left_running="$(tart list --source local --format json | jq -r '[.[] | select(.Running) | .Name] | join(",")')"
	r host_free_gb=$(($(data_free_kb) / 1048576))
}

for p in ${*:-layer child clean}; do "phase_$p"; done
