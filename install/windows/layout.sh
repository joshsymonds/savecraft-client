#!/usr/bin/env bash
# Produce a release-independent layout fingerprint before signing either
# executable. Use the current WiX definition with inert placeholder payloads.
set -euo pipefail
tmp=$(mktemp -d)
trap 'rm -f "$tmp/layout.msi" "$tmp/layout.wixpdb"; rmdir "$tmp"' EXIT
wix build -arch x64 -d Version=1.0.0 -d DaemonPath=go.mod -d TrayPath=go.mod \
    -o "$tmp/layout.msi" install/windows/savecraft.wxs >&2
fingerprint=$(powershell.exe -NoProfile -NonInteractive -File internal/svcmgr/package.ps1 -Layout "$tmp/layout.msi")
fingerprint=${fingerprint%$'\r'}
[[ $fingerprint =~ ^[a-zA-Z0-9+/]{43}=[.][a-zA-Z0-9+/]{43}=$ ]]
printf '%s' "$fingerprint"
