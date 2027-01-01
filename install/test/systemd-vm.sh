#!/usr/bin/env bash
# Run from repository root on x86_64 NixOS with QEMU on PATH (or set QEMU).
# The initramfs contains only tool closures and synthetic fixtures. No shared
# folders, disks, network adapters, host accounts or session sockets.
set -euo pipefail
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
guest=$root/guest
mkdir -p "$guest"/{bin,etc,proc,sys,dev,run,tmp,home,fixture}
export GOEXPERIMENT=jsonv2 CGO_ENABLED=0 GOMAXPROCS=1
for v in 1.0 2.0 3.0; do
    go build -tags savecraft_fixture -ldflags "-s -w -X main.version=$v" -o "$guest/fixture/$v" ./install/test
done
cp install/install.sh "$guest/fixture"
touch "$guest/fixture/disposable"
go test -c -tags savecraft_fixture -ldflags "-s -w" -o "$guest/fixture/lifecycle" ./tests/desktop
GUEST_STAGE="$guest/fixture" "$guest/fixture/lifecycle" -test.run '^TestStageGuest$'
chmod 644 "$guest/fixture/"{seed,echo.wasm}
systemd=$(readlink -f /run/current-system/systemd)
for tool in bash mount chmod chown mkdir ln cp cat sed tail grep mv rm date sleep touch stat flock setpriv ip openssl curl sha256sum mktemp uname cut head base64 systemctl; do
    path=$(readlink -f "/run/current-system/sw/bin/$tool")
    ln -s "$path" "$guest/bin/$tool"
    dirname "$(dirname "$path")"
done >"$root/packages"
ln -s bash "$guest/bin/sh"
ln -s "$systemd/lib/systemd/systemd" "$guest/bin/systemd"
echo '127.0.0.1 localhost' >"$guest/etc/hosts"
echo 'ID=fixture' >"$guest/etc/os-release"
echo 'root:x:0:0::/root:/bin/bash
deck:x:1200:1200::/home/Deck User:/bin/bash' >"$guest/etc/passwd"
echo 'root:x:0:
deck:x:1200:' >"$guest/etc/group"
openssl rand -hex 16 >"$guest/etc/machine-id"
cat >"$guest/init" <<'INIT'
#!/bin/bash
export PATH=/bin
set -ex
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mount -t tmpfs tmpfs /run
mount -t tmpfs tmpfs /home
mount -t tmpfs tmpfs /tmp
# PrivateTmp needs both temporary roots. A regular system manager
# also prepares the mount namespace staging directory at boot.
mkdir -p /var/tmp /run/systemd/mount-rootfs
chmod 1777 /tmp /var/tmp
mount -t cgroup2 none /sys/fs/cgroup
ip link set lo up
mkdir -p /run/systemd/system /etc/systemd/user /sys/fs/cgroup/deck
for unit in default basic sockets paths timers shutdown exit; do
    echo "[Unit]
Description=$unit
DefaultDependencies=no" >"/etc/systemd/user/$unit.target"
done
export HOME="/home/Deck User" USER=deck XDG_RUNTIME_DIR=/run/user/1200
export XDG_CONFIG_HOME="$HOME/.config"
mkdir -p "$HOME" "$XDG_RUNTIME_DIR"
chmod 700 "$XDG_RUNTIME_DIR"
chown 1200:1200 "$HOME" "$XDG_RUNTIME_DIR" /sys/fs/cgroup/deck /sys/fs/cgroup/deck/cgroup.{procs,threads,subtree_control}
echo $$ >/sys/fs/cgroup/deck/cgroup.procs
if setpriv --reuid=1200 --regid=1200 --clear-groups bash /fixture/test; then
    echo SAVECRAFT_VM_OK
fi
echo b >/proc/sysrq-trigger
INIT
cat >"$guest/fixture/test" <<'TEST'
set -euxo pipefail
systemd --user --log-target=console &
for i in {1..100}; do
    [[ ! -S $XDG_RUNTIME_DIR/systemd/private ]] || break
    sleep .1
done
/fixture/lifecycle -test.v -test.run '^TestSystemdLifecycle$'
# No journal in the initramfs. Capture the service's own errors without
# changing its namespace, identity or writable directories.
dropin="$XDG_CONFIG_HOME/systemd/user/savecraft-daemon.service.d"
mkdir -p "$dropin"
echo '[Service]
StandardError=append:%t/probe.log' >"$dropin/diagnostics.conf"
trap 'if [[ -f $XDG_RUNTIME_DIR/probe.log ]]; then cat "$XDG_RUNTIME_DIR/probe.log"; fi' EXIT
export SAVECRAFT_INSTALL_URL=file:///tmp SAVECRAFT_SERVER_URL=http://localhost
export SAVECRAFT_CACHE_DIR="$HOME/plugin cache" SAVECRAFT_STATUS_PORT=19182
mkdir /tmp/daemon
openssl genpkey -algorithm ED25519 -out /tmp/key
SAVECRAFT_ED25519_PUBKEY=$(openssl pkey -in /tmp/key -pubout -outform DER | base64)
export SAVECRAFT_ED25519_PUBKEY
install_version() {
    local bin=/tmp/daemon/savecraft-daemon-linux-amd64
    cp "/fixture/$1" "$bin"
    openssl pkeyutl -sign -rawin -inkey /tmp/key -in "$bin" -out "$bin.sig"
    SAVECRAFT_INSTALLER_VERSION=$1 bash /fixture/install.sh
    systemctl --user is-active savecraft-daemon
}
install_version 1.0
[[ -s "$SAVECRAFT_CACHE_DIR/fixture/parser.cache" ]]
assert_updated() {
    for attempt in {1..100}; do
        if curl --max-time 2 -fsS http://localhost:19182/boot | grep -F '"version":"2.0"'; then
            return
        fi
        sleep .1
    done
    return 1
}
curl -fsS -X POST http://localhost:19182/activate
assert_updated
systemctl --user restart savecraft-daemon
assert_updated
env_file="$XDG_CONFIG_HOME/savecraft/env"
echo 'SAVECRAFT_AUTH_TOKEN=fixture' >>"$env_file"
echo 'SAVECRAFT_SOURCE_UUID=11111111-1111-4111-8111-111111111111' >>"$env_file"
chmod 644 "$env_file"
# The running manager keeps its original search path. Reinstall over both
# an enabled legacy unit and an empty XDG template, without a cache override.
legacy="$env_file"
export XDG_CONFIG_HOME="$HOME/config files"
env_file="$XDG_CONFIG_HOME/savecraft/env"
mkdir -p "$XDG_CONFIG_HOME/savecraft"
echo '# Template' >"$env_file"
unset SAVECRAFT_CACHE_DIR

check_v3() {
    local boot
    boot=$(curl --retry 8 --retry-connrefused -fsS http://localhost:19182/boot)
    [[ $boot == '{"version":"3.0","state":"running","linked":'"$1"'}' ]]
}
install_version 3.0
check_v3 true
[[ $(stat -c %a "$legacy") == 600 ]]
# A manager may report the path of the bridge symlink. Compare file identity.
fragment=$(systemctl --user show -p FragmentPath --value savecraft-daemon)
[[ "$fragment" -ef "$XDG_CONFIG_HOME/systemd/user/savecraft-daemon.service" ]]
first=$(systemctl --user show -p InvocationID --value savecraft-daemon)
install_version 3.0
check_v3 true
second=$(systemctl --user show -p InvocationID --value savecraft-daemon)
[[ -n $first && -n $second && $first != "$second" ]]
grep -q 'SAVECRAFT_AUTH_TOKEN=fixture' "$env_file"
[[ $(stat -c %a "$env_file") == 600 ]]

# A later assignment overrides the original UUID even though both lines remain.
echo 'SAVECRAFT_SOURCE_UUID=22222222-2222-4222-8222-222222222222' >>"$env_file"
systemctl --user restart savecraft-daemon
check_v3 false
TEST
chmod +x "$guest/init"
# Archive the local runtime closure, without importing a host root filesystem.
mapfile -t packages < <(sort -u "$root/packages")
nix-store -qR "${packages[@]}" >"$root/closure"
(
    cd /
    printf "nix\nnix/store\n" | cpio --quiet -o -H newc --owner=0:0
    sed 's,^/,,' "$root/closure" | xargs -d '\n' -I{} find {} -name share -prune -o -print | cpio --quiet -o -H newc --owner=0:0
    cd "$guest"
    find . | cpio --quiet -o -H newc --owner=0:0
) | gzip -1 >"$root/initrd"
timeout 180 "${QEMU:-qemu-system-x86_64}" -nodefaults -no-reboot -display none -serial stdio \
    -machine accel=kvm:tcg -m 1024 -smp 1 -nic none -kernel /run/current-system/kernel \
    -initrd "$root/initrd" -append 'console=ttyS0 savecraft.disposable=1 quiet panic=1 rootfstype=ramfs' | tee "$root/output"
grep -q '^SAVECRAFT_VM_OK' "$root/output"
