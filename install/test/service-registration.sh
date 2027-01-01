#!/usr/bin/env bash
# Offline exercise of the real registration command and installer profile locks.
set -euo pipefail
cd "$(dirname "$0")/../.."
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
mkdir "$root/daemon"
binary="$root/daemon/savecraft-daemon-linux-$(go env GOARCH)"
go build -o "$binary" ./cmd/savecraftd
openssl genpkey -algorithm ED25519 -out "$root/key"
openssl pkeyutl -sign -rawin -inkey "$root/key" -in "$binary" -out "$binary.sig"
SAVECRAFT_ED25519_PUBKEY=$(openssl pkey -in "$root/key" -pubout -outform DER | base64)
export SAVECRAFT_ED25519_PUBKEY
export HOME="$root/home" PATH="$root:$PATH" SAVECRAFT_APP_NAME=savecraft
export SAVECRAFT_INSTALLER_VERSION=test SAVECRAFT_INSTALL_URL="file://$root"
export XDG_CONFIG_HOME="$HOME/new-config" SAVECRAFT_CACHE_DIR="$HOME/custom plugins/"
unset XDG_DATA_HOME XDG_CACHE_HOME SAVECRAFT_STATUS_PORT DBUS_SESSION_BUS_ADDRESS XDG_RUNTIME_DIR
profile=$XDG_CONFIG_HOME/savecraft
legacy=$HOME/.config/savecraft
mkdir -p "$legacy" "$SAVECRAFT_CACHE_DIR"
cat >"$root/systemctl" <<'STUB'
#!/usr/bin/env bash
[[ $* == '--user show --property=UnitPath --value' ]] || exit 2
# Keep the output pipe open until the second installer has finished.
exec 3<>"$HOME/release"
read -r -t 25 <&3 &
touch "$HOME/query"
wait
STUB
chmod +x "$root/systemctl"
mkfifo "$HOME/release"
timeout 16 bash install/install.sh >"$root/log" 2>&1 &
first=$!
for _ in {1..200}; do
    [[ ! -f "$HOME/query" ]] || break
    sleep .05
done
[[ -f "$HOME/query" ]]
for dir in "$profile" "$legacy"; do
    if flock -n "$dir" true; then exit 1; fi
done
timeout 15 bash install/install.sh --no-service >"$root/retry"
timeout 2 tee "$HOME/release" >/dev/null <<<release
status=0
wait "$first" || status=$?
[[ $status == 1 ]]
grep -Fq 'Failed to register daemon as OS service' "$root/log"
[[ -d ${SAVECRAFT_CACHE_DIR}updates ]]
grep -Fxq "SAVECRAFT_CACHE_DIR=${SAVECRAFT_CACHE_DIR%/}" "$profile/env"
grep -Fq "Plugins:  $SAVECRAFT_CACHE_DIR" "$root/retry"

# A retained override can also include a separator. Do not rewrite the profile.
printf 'SAVECRAFT_CACHE_DIR=%s\n' "$SAVECRAFT_CACHE_DIR" >"$profile/env"
env -u SAVECRAFT_CACHE_DIR bash install/install.sh --no-service >"$root/manual"
grep -Fxq "SAVECRAFT_CACHE_DIR=$SAVECRAFT_CACHE_DIR" "$profile/env"
grep -Fq "Plugins:  $SAVECRAFT_CACHE_DIR" "$root/manual"
