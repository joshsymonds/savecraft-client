#!/usr/bin/env bash
# Run with synthetic signed artifacts, fake systemctl and scripted local API.
set -euo pipefail
installer=$(realpath "$(dirname "$0")/../install.sh")
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
export HOME="$root/Deck User" PATH="$root:$PATH"
export XDG_CONFIG_HOME="$HOME/settings" XDG_CACHE_HOME="$HOME/cache" XDG_DATA_HOME="$HOME/data"
export SAVECRAFT_INSTALLER_VERSION=test SAVECRAFT_INSTALL_URL=file://"$root" SAVECRAFT_APP_NAME=savecraft
export SAVECRAFT_STATUS_PORT=9182 SAVECRAFT_CACHE_DIR="$HOME/custom plugins"
export SAVECRAFT_SERVER_URL=http://localhost:9999
unset DBUS_SESSION_BUS_ADDRESS XDG_RUNTIME_DIR
mkdir "$root/daemon"
case $(uname -m) in aarch64 | arm64) arch=arm64 ;; *) arch=amd64 ;; esac
binary=$root/daemon/savecraft-daemon-linux-$arch
cat >"$binary" <<'DAEMON'
#!/usr/bin/env bash
case "$1" in
 version) echo "savecraft-daemon v2";;
 install) touch "$HOME/service-called"; [[ $SCENARIO != install_error ]];;
 *) exit 2;;
esac
DAEMON
openssl genpkey -algorithm ED25519 -out "$root/key"
openssl pkeyutl -sign -rawin -inkey "$root/key" -in "$binary" -out "$binary.sig"
SAVECRAFT_ED25519_PUBKEY=$(openssl pkey -in "$root/key" -pubout -outform DER | base64)
export SAVECRAFT_ED25519_PUBKEY
cat >"$root/systemctl" <<'STUB'
#!/usr/bin/env bash
touch "$HOME/service-called"
[[ "$*" == "--user restart savecraft-daemon.service" && $SCENARIO != start_error ]]
STUB
cat >"$root/curl" <<'STUB'
#!/usr/bin/env bash
case "${!#}" in
 file://*)
   if [[ -f "$HOME/incoming" ]]; then
     flock -n "$XDG_CONFIG_HOME/savecraft" mv "$HOME/incoming" "$XDG_CONFIG_HOME/savecraft/env" || exit 8
   fi
   exec "$REAL_CURL" "$@";;
 */boot)
   [[ ! -f "$HOME/deadline" ]] || exit 7
   touch "$HOME/polled"
   [[ ${!#} == http://localhost:19190/boot ]] || exit 9
   case $SCENARIO in
    registered) echo '{"version":"v2","state":"registered","linked":false}';;
    old) echo '{"version":"v1","state":"running","linked":true}';;
    error) echo '{"version":"v2","state":"error"}';;
    linked) echo '{"version":"v2","state":"running","linked":true}';;
    *) echo '{"version":"v2","state":"running","linked":false}';;
   esac
   echo 200;;
 */link)
   touch "$HOME/polled"
   if [[ $SCENARIO == disconnected ]]; then exit 7; fi
   if [[ $SCENARIO == delayed ]]; then
    if [[ ! -f "$HOME/once" ]]; then
     touch "$HOME/once"
     echo '{"linkCode":"OLD","linkUrl":"https://example.org/link/OLD","expiresAt":"2000-01-01T00:00:00Z"}'
    elif [[ ! -f "$HOME/twice" ]]; then
     touch "$HOME/twice"
     printf '{}\n503\n'
     exit
    else
     echo '{"linkCode":"NEW","linkUrl":"https://example.org/link/NEW","expiresAt":"2099-01-01T00:00:00Z"}'
    fi
    echo 200
   else printf '{}\n404\n'; fi;;
 *) touch "$HOME/unexpected"; exit 1;;
esac
STUB
REAL_CURL=$(PATH=${PATH#*:} command -v curl)
export REAL_CURL
printf '#!/bin/sh\nexit 0\n' >"$root/sleep"
chmod +x "$root"/{systemctl,curl,sleep}
envfile=$XDG_CONFIG_HOME/savecraft/env
export SCENARIO=linked
# Single dots and repeated separators in roots must not turn the default plugin path into an invalid override.
env -u SAVECRAFT_CACHE_DIR HOME="$HOME/" XDG_CONFIG_HOME="$HOME//settings/" \
    XDG_CACHE_HOME="$HOME/././/cache/./" XDG_DATA_HOME="$HOME//data/" \
    bash "$installer" --no-service >"$root/log"
for path in "$envfile" "$XDG_CACHE_HOME/savecraft/" "$XDG_DATA_HOME/savecraft/plugins/" "$HOME/.local/bin/savecraft-daemon"; do
    grep -Fq "$path" "$root/log"
done
[[ -d "$XDG_DATA_HOME/savecraft/plugins/updates" ]]
rm "$envfile"

for mask in 022 002 077; do
    rmdir "${envfile%/*}"
    umask "$mask"
    bash "$installer" --no-service >"$root/log"
    [[ $(stat -c %a "$envfile") == 600 && $(stat -c %a "${envfile%/*}") == 700 ]]
    [[ -d "$SAVECRAFT_CACHE_DIR/updates" && -d "$XDG_CACHE_HOME/savecraft" ]]
    [[ ! -e "$HOME/service-called" && ! -e "$HOME/polled" ]]
    grep -Fxq "SAVECRAFT_CACHE_DIR=$SAVECRAFT_CACHE_DIR" "$envfile"
    env -u SAVECRAFT_CACHE_DIR bash "$installer" --no-service >"$root/log"
    grep -Fq "Plugins:  $SAVECRAFT_CACHE_DIR/" "$root/log"
    rm "$envfile"
done
legacy=$HOME/.config/savecraft/env
mkdir -p "${legacy%/*}"
printf 'SAVECRAFT_AUTH_TOKEN=fixture\nSAVECRAFT_SOURCE_UUID=source-a\nEXTRA=keep\nSAVECRAFT_CACHE_DIR=%s\n' "$HOME/old cache" >"$legacy"
cp "$legacy" "$root/original"
chmod 644 "$legacy"
# Simulate an interrupted migration. The old credentials must remain usable.
cat >"$root/interrupt" <<'STUB'
mv() {
    if [[ ${!#} != "$XDG_CONFIG_HOME/savecraft/env" ]]; then
        command mv "$@"
        return
    fi
    case $INTERRUPT in
        before) return 1 ;;
        concurrent) echo "OTHER=concurrent" >"${!#}" ;;
        after)
            command mv "$@"
            trap - EXIT
            exit 42
            ;;
    esac
    command mv "$@"
}
STUB
if INTERRUPT=before BASH_ENV="$root/interrupt" bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
[[ ! -e $envfile && $(stat -c %a "$legacy") == 600 ]]
if compgen -G "${envfile%/*}/.env.*"; then exit 1; fi
cmp "$legacy" "$root/original"
if INTERRUPT=concurrent BASH_ENV="$root/interrupt" bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
grep -Fxq 'OTHER=concurrent' "$envfile"
rm "$envfile"
# Stop immediately after publication without running the installer's EXIT trap.
status=0
TMPDIR="$root" INTERRUPT=after BASH_ENV="$root/interrupt" bash "$installer" --no-service >"$root/log" 2>&1 || status=$?
[[ $status == 42 && $(stat -c %h "$envfile") == 1 ]]
cmp "$envfile" "$root/original"
cmp "$legacy" "$root/original"
bash "$installer" --no-service >"$root/log"
[[ -d "$HOME/old cache/updates" ]]
cmp "$envfile" "$root/original"
# With the migrated profile removed offline, no legacy credentials can return.
rm "$envfile"
bash "$installer" --no-service >"$root/log"
if grep -E 'SAVECRAFT_(AUTH_TOKEN|SOURCE_UUID)=' "$envfile"; then exit 1; fi
grep -Fxq 'EXTRA=keep' "$legacy"
# A second writer must be excluded at the rename, even for an existing template.
REAL_MV=$(command -v mv)
export REAL_MV
cat >"$root/mv" <<'STUB'
#!/usr/bin/env bash
if [[ ${!#} == "$XDG_CONFIG_HOME/savecraft/env" ]]; then
    flock -n -E 42 "$XDG_CONFIG_HOME/savecraft" true
    [[ $? == 42 ]] || exit 1
    touch "$HOME/locked"
fi
exec "$REAL_MV" "$@"
STUB
chmod +x "$root/mv"
for template in "" "# Template"; do
    cp "$root/original" "$legacy"
    printf '%s\n' "$template" >"$envfile"
    bash "$installer" --no-service >"$root/log"
    cmp "$envfile" "$root/original"
    [[ -f "$HOME/locked" ]]
    rm "$HOME/locked"
done
rm "$root/mv"
cp "$root/original" "$legacy"
# A daemon save during download supersedes the template selected for migration.
printf '# Template\n' >"$envfile"
printf 'SAVECRAFT_AUTH_TOKEN=new\nSAVECRAFT_CACHE_DIR=%s\n' "$HOME/new cache" >"$HOME/incoming"
cp "$HOME/incoming" "$root/saved"
bash "$installer" --no-service >"$root/log"
cmp "$envfile" "$root/saved"
cmp "$legacy" "$root/original"
[[ -d "$HOME/new cache/updates" ]]

# A failed read is not evidence that the destination is an empty template.
REAL_GREP=$(command -v grep)
export REAL_GREP
cat >"$root/grep" <<'STUB'
#!/usr/bin/env bash
if [[ ${!#} == "$XDG_CONFIG_HOME/savecraft/env" ]]; then exit 2; fi
exec "$REAL_GREP" "$@"
STUB
chmod +x "$root/grep"
cp "$root/saved" "$envfile"
if bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
cmp "$envfile" "$root/saved"
rm "$root/grep"
cp "$root/original" "$envfile"

printf '  SAVECRAFT_STATUS_PORT=19190\r\n' >>"$envfile"
cp "$envfile" "$root/original"
chmod 644 "$legacy" "$envfile"
chmod 755 "${envfile%/*}"
# Advance the shell clock past the deadline between pending and the next poll.
cat >"$root/clock" <<'CLOCK'
sleep() { SECONDS=$((SECONDS + 31)); touch "$HOME/deadline"; }
CLOCK
SCENARIO=pending BASH_ENV="$root/clock" bash "$installer" >"$root/log" 2>&1
[[ -f "$HOME/deadline" ]]
grep -qi pending "$root/log"
rm "$HOME/deadline"
for SCENARIO in linked delayed pending disconnected registered old error install_error start_error; do
    status=0
    bash "$installer" >"$root/log" 2>&1 || status=$?
    cat "$root/log"
    if grep -q $'\033' "$root/log"; then
        echo "Installer printed terminal escapes to a file" >&2
        exit 1
    fi
    cmp "$envfile" "$root/original"
    [[ $(stat -c %a "$envfile") == 600 && $(stat -c %a "${envfile%/*}") == 700 ]]
    [[ ! -e "$HOME/unexpected" && $(stat -c %a "$legacy") == 600 ]]
    case $SCENARIO in
        linked) [[ $status == 0 ]] && grep -q 'already linked' "$root/log" || exit 1 ;;
        delayed) [[ $status == 0 ]] && grep -q '/link/NEW' "$root/log" || exit 1 ;;
        pending) [[ $status == 0 ]] && grep -qi pending "$root/log" || exit 1 ;;
        *) [[ $status != 0 ]] ;;
    esac
    if [[ $SCENARIO != linked ]]; then ! grep -q 'already linked' "$root/log" || exit 1; fi
done

# A wget-only desktop must still verify readiness after a signed download.
mkdir "$root/tools"
for tool in bash stat uname flock mkdir chmod mktemp rm mv openssl sed tail touch cat grep; do
    ln -s "$(command -v "$tool")" "$root/tools/$tool"
done
cat >"$root/tools/wget" <<'STUB'
#!/usr/bin/env bash
case "${!#}" in
    file://*) cat "${4#file://}" >"$3" ;;
    */boot) echo '{"version":"v2","state":"running","linked":true}' ;;
    *) exit 1 ;;
esac
STUB
chmod +x "$root/tools/wget"
ln -s "$root/systemctl" "$root/tools/systemctl"
SCENARIO=linked PATH="$root/tools" bash "$installer" >"$root/log"
grep -q 'already linked' "$root/log"

# Refuse a redirected or unrelated cache before creating anything in it.
mkdir -p "$HOME/Documents/Taxes" "$HOME/Documents/Photos"
printf 'SAVECRAFT_CACHE_DIR=%s\n' "$HOME/Documents" >"$envfile"
if bash "$installer" --no-service >"$root/log" 2>&1; then
    echo "accepted unrelated empty directories as game caches" >&2
    exit 1
fi
[[ ! -e "$HOME/Documents/updates" ]]
rmdir "$HOME/Documents/Taxes" "$HOME/Documents/Photos"
touch "$HOME/Documents/notes"
ln -s "$HOME" "$HOME/alias"
: >"$envfile"
for root_cache in "$HOME/./alias/cache" "$HOME/Documents/../cache"; do
    if XDG_CACHE_HOME="$root_cache" bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
done
for cache in "$HOME/alias" "$HOME/Documents" "$HOME/old cache/.." "$XDG_CACHE_HOME"; do
    printf 'SAVECRAFT_CACHE_DIR=%s\n' "$cache" >"$envfile"
    if bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
    [[ ! -e "$cache/updates" ]]
done

# Flat and current generations can coexist. A symlink is never a parser.
game="$HOME/old cache/game"
# Empty residue in the default application cache and named stages in
# custom caches both allow reinstall.
mkdir "$XDG_DATA_HOME/savecraft/plugins/d2r"
: >"$envfile"
env -u SAVECRAFT_CACHE_DIR bash "$installer" --no-service >"$root/log"
printf 'SAVECRAFT_CACHE_DIR=%s\n' "$HOME/old cache" >"$envfile"
mkdir "$game"
touch "$game/.parser-123456"
bash "$installer" --no-service >"$root/log"
rm "$game/.parser-123456"
for file in .parser-notes version.txt; do
    touch "$game/$file"
    if bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
    rm "$game/$file"
done
ln -s "$envfile" "$game/.parser-123"
if bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
rm "$game/.parser-123"
touch "$game/parser.wasm"
bash "$installer" --no-service >"$root/log"
ln -s "$game/parser.wasm" "$game/parser.cache"
if bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
rm "$game/parser.cache"
touch "$game/parser.cache"
bash "$installer" --no-service >"$root/log"
rm "$game/parser.wasm"
bash "$installer" --no-service >"$root/log"

# An unrelated file beside a real marker must stop publication.
echo 'personal' >"$game/notes"
installed=$HOME/.local/bin/savecraft-daemon
echo 'old daemon' >"$installed"
cp "$envfile" "$root/prior"
if bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
grep -Fxq 'old daemon' "$installed"
cmp "$envfile" "$root/prior"
grep -Fxq 'personal' "$game/notes"

# A configuration alias must not change the mode of an unrelated save.
rm "$game/notes"
mv "$envfile" "$root/saved-env"
printf 'unrelated\n' >"$root/game-save"
chmod 644 "$root/game-save"
ln "$root/game-save" "$envfile"
if bash "$installer" --no-service >"$root/log" 2>&1; then exit 1; fi
[[ $(stat -c %a "$root/game-save") == 644 ]]
rm "$envfile"
mv "$root/saved-env" "$envfile"
