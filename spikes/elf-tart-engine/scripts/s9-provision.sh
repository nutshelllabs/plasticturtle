#!/bin/bash
# s9-provision.sh — the provisioning script s9-layer.sh runs IN THE GUEST, sent
# on ssh stdin (`bash -s`). It stands in for a real image layer (toolchains,
# caches, settings) with things that are cheap to install and easy to check:
#   - a root-owned file under /usr/local and a user file under ~admin
#   - a user defaults domain
#   - a NEW TCC grant the parent does not have: Accessibility for the S6
#     sample app's bundle id (what a UI-testing layer would pre-grant).
#     Written straight into the system TCC.db, which works only because the
#     Cirrus images ship with SIP disabled. (The images already grant Screen
#     Recording and Accessibility to sshd-keygen-wrapper, so screencapture
#     over ssh needs nothing from this layer.)
set -euo pipefail
LAYER=${LAYER_ID:-elfspike-layer}

sudo -n mkdir -p /usr/local/elf-layer
printf 'layer=%s\nprovisioned=%s\n' "$LAYER" "$(date -u +%FT%TZ)" | sudo -n tee /usr/local/elf-layer/VERSION >/dev/null
mkdir -p ~/elf-layer
echo "$LAYER" >~/elf-layer/marker
defaults write dev.elf.spike.layer id -string "$LAYER"

TCC="/Library/Application Support/com.apple.TCC/TCC.db"
client=dev.elf.spike.ElfSample
# auth_value 2 = allowed, auth_reason 4 = system set, client_type 0 = bundle id.
sudo -n sqlite3 "$TCC" "INSERT OR REPLACE INTO access
	(service, client, client_type, auth_value, auth_reason, auth_version, flags, last_modified)
	VALUES ('kTCCServiceAccessibility', '$client', 0, 2, 4, 1, 0, CAST(strftime('%s','now') AS INTEGER));"
echo "provisioned $LAYER"
