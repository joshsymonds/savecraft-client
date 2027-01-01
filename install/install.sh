#!/usr/bin/env bash
set -euo pipefail

# ---------------------------------------------------------------------------
# Savecraft Daemon Installer
# Designed for Linux desktops and Steam Deck (SteamOS).
# ---------------------------------------------------------------------------

# All configuration is injected by the install worker at serve time.
# For local/manual use, set these env vars before running the script.
readonly INSTALLER_VERSION="${SAVECRAFT_INSTALLER_VERSION:?SAVECRAFT_INSTALLER_VERSION must be set}"
readonly INSTALL_URL="${SAVECRAFT_INSTALL_URL:?SAVECRAFT_INSTALL_URL must be set}"
readonly ED25519_PUBKEY_B64="${SAVECRAFT_ED25519_PUBKEY:?SAVECRAFT_ED25519_PUBKEY must be set}"

readonly APP_NAME="${SAVECRAFT_APP_NAME:-savecraft}"
[[ ${APP_NAME} =~ ^[a-zA-Z0-9_-]+$ && ${HOME} == /* ]] || exit 1
[[ ${XDG_CONFIG_HOME:-} == /* ]] || XDG_CONFIG_HOME="$HOME/.config"
[[ ${XDG_CACHE_HOME:-} == /* ]] || XDG_CACHE_HOME="$HOME/.cache"
[[ ${XDG_DATA_HOME:-} == /* ]] || XDG_DATA_HOME="$HOME/.local/share"
# Match filepath.Join for redundant separators and dots without resolving ..
# or symlinks. Keep explicit plugin overrides subject to strict validation.
for root in HOME XDG_CONFIG_HOME XDG_CACHE_HOME XDG_DATA_HOME; do
    path=${!root}/
    while [[ $path == *//* ]]; do path=${path//\/\//\/}; done
    while [[ $path == */./* ]]; do path=${path//\/.\//\/}; done
    [[ $path == / ]] || path=${path%/}
    printf -v "$root" '%s' "$path"
done
export XDG_CONFIG_HOME XDG_CACHE_HOME XDG_DATA_HOME
readonly BIN_DIR="${HOME%/}/.local/bin"
readonly CONFIG_DIR="${XDG_CONFIG_HOME%/}/${APP_NAME}"
readonly CACHE_DIR="${XDG_CACHE_HOME%/}/${APP_NAME}"
readonly DATA_DIR="${XDG_DATA_HOME%/}/${APP_NAME}"
readonly BINARY_NAME="${APP_NAME}-daemon"
# Temp files for download — module-level so the EXIT trap can clean them up.
TMP_BINARY=""
TMP_SIG=""
TMP_ENV=""

cleanup() {
    if [[ -n "$TMP_ENV" ]]; then rm -f "$TMP_ENV"; fi
    if [[ -n "${TMP_BINARY}" ]]; then rm -f "${TMP_BINARY}"; fi
    if [[ -n "${TMP_SIG}" ]]; then rm -f "${TMP_SIG}"; fi
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# Use the desktop palette on true-color terminals. Redirected output and
# terminals with their own contrast preferences keep plain, labeled text.
label() {
    local color=$1 text=$2
    if [[ -t 1 && -z ${NO_COLOR:-} && ${TERM:-} != dumb && ${COLORTERM:-} =~ ^(truecolor|24bit)$ ]]; then
        printf '  \033[1;38;2;%sm%s\033[0m' "$color" "$text"
    else
        printf '  %s' "$text"
    fi
}

info() {
    label '200;198;223' '›'
    printf ' %s\n' "$*"
}
ok() {
    label '155;238;222' 'OK'
    printf '  %s\n' "$*"
}
warn() {
    label '255;218;145' 'Notice' >&2
    printf '  %s\n' "$*" >&2
}
die() {
    label '255;155;145' 'error:' >&2
    printf ' %s\n' "$*" >&2
    exit 1
}

# ---------------------------------------------------------------------------
# detect_arch — map uname -m to Go-style arch names
# ---------------------------------------------------------------------------
detect_arch() {
    local machine
    machine="$(uname -m)"
    case "${machine}" in
        x86_64 | amd64) echo "amd64" ;;
        aarch64 | arm64) echo "arm64" ;;
        *) die "Unsupported architecture: ${machine}" ;;
    esac
}

# ---------------------------------------------------------------------------
# detect_os — only Linux is supported
# ---------------------------------------------------------------------------
detect_os() {
    local kernel
    kernel="$(uname -s)"
    case "${kernel}" in
        Linux) echo "linux" ;;
        *) die "Unsupported operating system: ${kernel}. Only Linux is supported." ;;
    esac
}

# ---------------------------------------------------------------------------
# verify_signature — Ed25519 signature check via openssl
#   $1  path to the binary
#   $2  path to the .sig file (raw Ed25519 signature)
# Returns 0 on success, 1 on failure.
# ---------------------------------------------------------------------------
verify_signature() {
    local binary_path="$1"
    local sig_path="$2"
    local tmp_pem

    if ! command -v openssl >/dev/null 2>&1; then
        die "signature verification requires openssl, which was not found.
  SteamOS:  sudo steamos-readonly disable && sudo pacman -S openssl
  Debian:   sudo apt-get install openssl
Aborting — refusing to run an unverified installer."
    fi

    tmp_pem="$(mktemp)"
    # shellcheck disable=SC2064
    trap "rm -f '${tmp_pem}'" RETURN

    # Build a PEM public key file from the embedded base64 key.
    {
        echo "-----BEGIN PUBLIC KEY-----"
        echo "${ED25519_PUBKEY_B64}"
        echo "-----END PUBLIC KEY-----"
    } >"${tmp_pem}"

    if openssl pkeyutl -verify \
        -pubin -inkey "${tmp_pem}" \
        -sigfile "${sig_path}" \
        -in "${binary_path}" \
        -rawin 2>/dev/null; then
        return 0
    else
        return 1
    fi
}

# ---------------------------------------------------------------------------
# download — fetch a URL to a local path; curl with wget fallback
#   $1  URL
#   $2  output path
# ---------------------------------------------------------------------------
download() {
    local url="$1"
    local out="$2"

    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --retry 3 --retry-delay 2 -o "${out}" "${url}"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O "${out}" "${url}"
    else
        die "Neither curl nor wget found. Install one and re-run."
    fi
}

# ---------------------------------------------------------------------------
# register_service — register the daemon as an OS service
# Delegates to the daemon binary, which writes the platform-native
# service config (systemd unit with security hardening, etc.).
# ---------------------------------------------------------------------------
register_service() {
    info "Registering daemon as OS service..."
    # Keep the locks in the installer only. A systemctl helper can outlive
    # a registration timeout and must not keep the next installer blocked.
    (
        exec {profile_fd}<&-
        if [[ -n ${legacy_fd:-} ]]; then exec {legacy_fd}<&-; fi
        "${BIN_DIR}/${BINARY_NAME}" install
    ) || die "Failed to register daemon as OS service"
    ok "Daemon registered as OS service"
}

# Check before mkdir or chmod, including redirects in an existing parent.
check_directory() {
    local dir=$1
    [[ $dir == /* && $dir != *$'\n'* && $dir != *$'\r'* && /$dir/ != *'/../'* && /$dir/ != *'/./'* ]] \
        || die "Expected absolute directory without traversal: $dir"
    while [[ -n $dir ]]; do
        [[ ! -L $dir ]] || die "Refusing symlink at $dir"
        dir=${dir%/*}
    done
}

secure_config() {
    local dir=$1
    check_directory "$dir"
    [[ -d $dir ]] || return 0
    chmod 700 "$dir"
    [[ ! -L $dir/env ]] || die "Refusing symlink at $dir/env"
    if [[ -e $dir/env ]]; then
        [[ -f $dir/env ]] || die "Expected regular file at $dir/env"
        [[ $(stat -c %h "$dir/env") == 1 ]] || die "Refusing hard-linked configuration at $dir/env"
        chmod 600 "$dir/env"
    fi
}

# EnvironmentFile overrides the unit's Environment. A migrated profile must
# inherit the new writable config root, even if the old file named its own.
copy_legacy_profile() {
    sed '/^[[:space:]]*XDG_CONFIG_HOME[[:space:]]*=/d' "$1" >"$TMP_ENV"
}

# ---------------------------------------------------------------------------
# create_env_template — write a commented env file if one doesn't exist
# ---------------------------------------------------------------------------
create_env_template() {
    local legacy=$1 target="$CONFIG_DIR/env"
    if [[ -e $target ]]; then
        if [[ $legacy != "$target" ]]; then
            TMP_ENV=$(mktemp "$CONFIG_DIR/.env.XXXXXXXX")
            copy_legacy_profile "$legacy"
            mv -T "$TMP_ENV" "$target"
            TMP_ENV=""
        fi
        return
    fi

    TMP_ENV=$(mktemp "$CONFIG_DIR/.env.XXXXXXXX")
    if [[ -f $legacy && $legacy != "$target" ]]; then
        copy_legacy_profile "$legacy"
    else
        {
            echo "# Savecraft Daemon configuration"
            echo "# The daemon registers automatically on first start and writes"
            echo "# SAVECRAFT_AUTH_TOKEN and SAVECRAFT_SOURCE_UUID to this file."
            echo ""
            # Write actual values from env vars if provided, otherwise commented template
            if [[ -n "${SAVECRAFT_SERVER_URL:-}" ]]; then
                echo "SAVECRAFT_SERVER_URL=${SAVECRAFT_SERVER_URL}"
            else
                echo "# Server URL (default: https://api.savecraft.gg)"
                echo "# SAVECRAFT_SERVER_URL=https://api.savecraft.gg"
            fi
            echo ""
            if [[ -n "${SAVECRAFT_INSTALL_URL:-}" ]]; then
                echo "SAVECRAFT_INSTALL_URL=${SAVECRAFT_INSTALL_URL}"
            else
                echo "# Install URL for daemon updates (default: https://install.savecraft.gg)"
                echo "# SAVECRAFT_INSTALL_URL=https://install.savecraft.gg"
            fi
            echo ""
            echo "# Log level: debug, info, warn, error (default: info)"
            echo "# SAVECRAFT_LOG_LEVEL=info"
        } >"$TMP_ENV"
    fi
    # Publish only complete contents. Never replace a concurrently created env.
    # One same-directory rename leaves no second link after an interruption.
    # GNU mv -n can report success when it skipped an existing destination.
    mv -nT "$TMP_ENV" "$target" && [[ ! -e $TMP_ENV ]] || die "Could not publish configuration at $target"
    TMP_ENV=""

    info "Created env template at ${CONFIG_DIR}/env"
}

# ---------------------------------------------------------------------------
# is_token_expired — check if an RFC3339 expiresAt timestamp is in the past
#   $1  expiresAt string (e.g. "2026-03-03T12:20:00Z")
#   Returns 0 if expired or unparseable, 1 if still valid.
# ---------------------------------------------------------------------------
is_token_expired() {
    local expires_at="$1"
    if [[ -z "${expires_at}" ]]; then
        return 0
    fi

    local expires_epoch now_epoch
    expires_epoch="$(date -d "${expires_at}" +%s 2>/dev/null || true)"
    if [[ -z "${expires_epoch}" ]]; then
        # Can't parse — treat as expired to be safe.
        return 0
    fi
    now_epoch="$(date +%s)"
    if [[ ${now_epoch} -ge ${expires_epoch} ]]; then
        return 0
    fi
    return 1
}

# ---------------------------------------------------------------------------
# Only grep status 1 means absent. A read error must never authorize replacement.
profile_matches() {
    local status=0
    grep "$1" "$2" >/dev/null || status=$?
    ((status <= 1)) || die "Could not read configuration at $2"
    ((status == 0))
}

# Read only individual settings. Never execute the env file as shell code.
setting() {
    local value file=${3:-$CONFIG_DIR/env}
    if [[ ! -f $file ]] || ! profile_matches "^[[:space:]]*$1=" "$file"; then
        printf '%s' "$2"
        return
    fi
    value=$(sed -n "s/^[[:space:]]*$1=[[:space:]]*//p" "$file" | tail -1 | sed 's/[[:space:]]*$//') || return 1
    case "$value" in
        \"*\")
            value=${value:1:-1}
            # Match systemd's double-quoted escapes without expanding the path.
            if [[ $1 == SAVECRAFT_CACHE_DIR ]]; then
                value=$(sed -E 's/\\(["\\$`])/\1/g' <<<"$value") || return 1
            fi
            ;;
        \'*\') value=${value:1:-1} ;;
    esac
    printf '%s' "$value"
}

# The local API emits compact JSON with simple string fields.
field() {
    sed -n 's/.*"'"$1"'"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' <<<"$2"
}

# Set response and status in wait_for_link only for this user service launch.
local_get() {
    local raw headers
    if command -v curl >/dev/null; then
        raw=$(curl -q --noproxy '*' --max-time 2 -si "$1" 2>/dev/null) || return 1
    else
        # Wget exits 8 on HTTP errors. Keep the headers for pending 404/503 replies.
        raw=$(wget --no-proxy --max-redirect=0 -T 2 -t 1 -q --save-headers --content-on-error -O - "$1") \
            || [[ $? == 8 ]] || return 1
    fi
    headers=${raw%%$'\r\n\r\n'*}
    [[ $headers != "$raw" && $headers$'\r\n' == *$'\r\nX-Savecraft-Invocation: '"$2"$'\r\n'* ]] || return 1
    [[ $headers =~ ^HTTP/[0-9.]+[[:space:]]([0-9]{3})[[:space:]] ]] || return 1
    status=${BASH_REMATCH[1]}
    response=${raw#*$'\r\n\r\n'}
}

wait_for_link() {
    local base_url=$1 expected=$2 response status state version link_url expires_at code invocation
    # A successful restart can precede a bind failure on another user's port.
    invocation=$(systemctl --user show -p InvocationID --value "$BINARY_NAME.service") || return 1
    [[ $invocation =~ ^[0-9a-f]{32}$ && $invocation != 00000000000000000000000000000000 ]] || return 1
    local deadline=$((SECONDS + 30)) attempt pending=false
    for ((attempt = 0; attempt < 15 && SECONDS < deadline; attempt++)); do
        if ((attempt)); then sleep 1; fi
        ((SECONDS < deadline)) || break
        pending=false
        local_get "$base_url/boot" "$invocation" || continue
        [[ $status == 200 ]] || continue
        version=$(field version "$response")
        [[ $version == "$expected" ]] || continue
        state=$(field state "$response")
        case $state in
            running | registered) ;;
            error) return 1 ;;
            *) continue ;;
        esac
        if [[ $state == running && $response =~ \"linked\"[[:space:]]*:[[:space:]]*true[[:space:]]*[,}] ]]; then
            ok "Device is already linked to your account."
            return
        fi

        # A 404 from an older daemon is ambiguous. Expiry is refreshed by
        # the daemon. Re-pairing would detach a previously linked account.
        local_get "$base_url/link" "$invocation" || continue
        if [[ $status == 200 ]]; then
            link_url=$(field linkUrl "$response")
            code=$(field linkCode "$response")
            expires_at=$(field expiresAt "$response")
            if [[ -n $code && $link_url == http*://*/link/"$code" ]] && ! is_token_expired "$expires_at"; then
                ok "Device registered. Open this private link in your browser to connect your account."
                printf '    %s\n' "$link_url"
                return
            fi
        fi
        [[ $state == running && $status =~ ^(404|503)$ ]] || continue
        pending=true
    done
    [[ $pending == true ]] || return 1
    warn "Account confirmation pending. Check $base_url/link for the current link."
}

# ---------------------------------------------------------------------------
# Select the same settings for validation and subsequent migration.
profile_source() {
    local legacy="$HOME/.config/$APP_NAME/env" target="$CONFIG_DIR/env"
    if [[ ! -e $target && -f $legacy ]]; then
        printf '%s' "$legacy"
    elif [[ $target != "$legacy" && -f $legacy && -f $target ]] \
        && ! profile_matches '^[[:space:]]*[^#[:space:]]' "$target" \
        && profile_matches '^[[:space:]]*SAVECRAFT_AUTH_TOKEN=[^[:space:]]' "$legacy"; then
        printf '%s' "$legacy"
    else
        printf '%s' "$target"
    fi
}

# The XDG profile is now authoritative. Retire only credentials that were
# copied successfully, including an interrupted migration retried on reinstall.
# Leave other settings and distinct legacy accounts alone.
retire_legacy_credentials() {
    local legacy=$1 target="$CONFIG_DIR/env" token source current_token current_source
    [[ -f $legacy && ! $legacy -ef $target ]] || return 0
    token=$(setting SAVECRAFT_AUTH_TOKEN "" "$legacy")
    [[ -n $token ]] || return 0
    current_token=$(setting SAVECRAFT_AUTH_TOKEN "" "$target")
    source=$(setting SAVECRAFT_SOURCE_UUID "" "$legacy")
    current_source=$(setting SAVECRAFT_SOURCE_UUID "" "$target")
    [[ $token == "$current_token" && $source == "$current_source" ]] || return 0
    TMP_ENV=$(mktemp "${legacy%/*}/.env.XXXXXXXX")
    sed -E '/^[[:space:]]*SAVECRAFT_(AUTH_TOKEN|SOURCE_UUID|REGISTRATION_ID)=/d' "$legacy" >"$TMP_ENV"
    mv -T "$TMP_ENV" "$legacy"
    TMP_ENV=""
}

# Mirror pluginmgr.CheckServiceCache for both generations of the cache.
is_cache_directory() {
    local file found=false stage=false metadata=false
    [[ -d $1 && -r $1 && -x $1 ]] || return 1
    for file in "$1"/* "$1"/.[!.]* "$1"/..?*; do
        [[ ! -L $file ]] || return 1
        [[ -e $file ]] || continue
        [[ -f $file ]] || return 1
        if [[ ${1##*/} == updates ]]; then
            case ${file##*/} in
                daemon-update.tmp | daemon-update.tmp.sig | tray-release.json | tray-release.json.tmp) continue ;;
                *) return 1 ;;
            esac
        fi
        case ${file##*/} in
            parser.cache | parser.wasm) found=true ;;
            parser.wasm.sig | sha256.txt | version.txt) metadata=true ;;
            .parser-*)
                [[ ${file##*/} =~ ^\.parser-[0-9]+$ ]] || return 1
                stage=true
                ;;
            *) return 1 ;;
        esac
    done
    # Only the default location identifies an empty game directory.
    [[ ${1##*/} == updates || $found == true ||
        ($metadata == false && ($stage == true || ${1%/*} == "$DATA_DIR/plugins")) ]]
}

# Sets profile and plugins in main, both before download and under lock.
validate_profile() {
    secure_config "$HOME/.config/$APP_NAME"
    secure_config "$CONFIG_DIR"
    check_directory "$BIN_DIR"
    check_directory "$CACHE_DIR"
    check_directory "$DATA_DIR"
    profile=$(profile_source)
    plugins=$(setting SAVECRAFT_CACHE_DIR "${SAVECRAFT_CACHE_DIR:-}" "$profile")
    plugins=${plugins:-$DATA_DIR/plugins}
    while [[ $plugins != / && $plugins == */ ]]; do plugins=${plugins%/}; done
    check_directory "$plugins/updates"
    local root
    for root in "$HOME" "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME" "$BIN_DIR" "$CONFIG_DIR" "$CACHE_DIR" "$DATA_DIR"; do
        [[ $plugins != / && $plugins != *//* && $root/ != "$plugins/"* ]] \
            || die "Use an absolute, dedicated SAVECRAFT_CACHE_DIR"
    done
    local entry
    for entry in "$plugins"/* "$plugins"/.[!.]* "$plugins"/..?*; do
        [[ ! -L $entry ]] || die "Refusing symlink in plugin cache"
        [[ -e $entry ]] || continue
        is_cache_directory "$entry" \
            || die "SAVECRAFT_CACHE_DIR must be dedicated to plugins: $plugins"
    done
}

main() {
    local no_service=false

    # Parse arguments
    for arg in "$@"; do
        case "${arg}" in
            --no-service | --no-systemd) no_service=true ;;
            --help | -h)
                echo "Usage: install.sh [--no-service]"
                echo ""
                echo "Options:"
                echo "  --no-service   Skip OS service registration (for Docker/testing)"
                exit 0
                ;;
            *) die "Unknown argument: ${arg}" ;;
        esac
    done

    echo ""
    label '255;218;145' 'Savecraft'
    printf '  Desktop setup  ·  v%s\n' "$INSTALLER_VERSION"
    echo ""

    # Detect platform
    local os arch
    os="$(detect_os)"
    arch="$(detect_arch)"
    info "Platform: ${os}/${arch}"

    # Create directories
    umask 077
    local plugins status_port profile
    validate_profile

    mkdir -p "$BIN_DIR" "$CONFIG_DIR" "$CACHE_DIR" "$DATA_DIR"
    chmod 700 "$CONFIG_DIR"
    info "Created directories"

    # Check if we can skip the download (same binary already installed)
    local artifact="${BINARY_NAME}-${os}-${arch}"
    local binary_url="${INSTALL_URL}/daemon/${artifact}"
    local sig_url="${INSTALL_URL}/daemon/${artifact}.sig"
    local manifest_url="${INSTALL_URL}/daemon/manifest.json"
    local skip_download=false

    if [[ -x "${BIN_DIR}/${BINARY_NAME}" ]] && command -v sha256sum >/dev/null 2>&1; then
        local tmp_manifest tmp_manifest_sig
        tmp_manifest="$(mktemp)"
        tmp_manifest_sig="$(mktemp)"
        # The manifest and its detached signature must BOTH download and the
        # signature must verify before ANY field is trusted for a skip
        # decision. An unsigned/forged manifest never produces a no-op — it
        # falls through to the normal, binary-signature-verified download
        # (finding 5.2). verify_signature hard-fails if openssl is absent
        # (finding 5.1), consistent with the rest of the install.
        if download "${manifest_url}" "${tmp_manifest}" 2>/dev/null \
            && download "${manifest_url}.sig" "${tmp_manifest_sig}" 2>/dev/null \
            && verify_signature "${tmp_manifest}" "${tmp_manifest_sig}"; then
            # Manifest authenticity established — only now read a field.
            # Manifest format: "linux-amd64": { ... "sha256": "hexstring" ... }
            local expected_hash
            expected_hash="$(grep -A5 "\"${os}-${arch}\"" "${tmp_manifest}" \
                | grep '"sha256"' \
                | head -1 \
                | sed 's/.*"sha256"[[:space:]]*:[[:space:]]*"\([a-f0-9]*\)".*/\1/')"
            if [[ -n "${expected_hash}" ]]; then
                local local_hash
                local_hash="$(sha256sum "${BIN_DIR}/${BINARY_NAME}" | cut -d' ' -f1)"
                if [[ "${local_hash}" == "${expected_hash}" ]]; then
                    skip_download=true
                fi
            fi
        fi
        rm -f "${tmp_manifest}" "${tmp_manifest_sig}"
    fi

    if [[ "${skip_download}" != "true" ]]; then
        TMP_BINARY="$(mktemp "$BIN_DIR/.daemon.XXXXXXXX")"
        TMP_SIG="$(mktemp)"

        info "Downloading ${artifact}..."
        download "${binary_url}" "${TMP_BINARY}" \
            || die "Failed to download ${artifact} from ${binary_url}"

        info "Downloading ${artifact}.sig..."
        download "${sig_url}" "${TMP_SIG}" \
            || die "Failed to download ${artifact}.sig from ${sig_url}"

        # Verify signature
        info "Verifying Ed25519 signature..."
        if verify_signature "${TMP_BINARY}" "${TMP_SIG}"; then
            ok "Signature verified"
        else
            die "Signature verification FAILED — aborting install"
        fi
    fi

    # Share the daemon's env parent directory lock across atomic renames.
    # A registration may have replaced a template during the download.
    local profile_fd legacy_fd legacy_dir="$HOME/.config/$APP_NAME"
    if [[ -d $legacy_dir && ! $legacy_dir -ef $CONFIG_DIR ]]; then
        exec {legacy_fd}<"$legacy_dir"
        flock -x "$legacy_fd" || die "Cannot lock legacy configuration"
    fi
    exec {profile_fd}<"$CONFIG_DIR"
    flock -x "$profile_fd" || die "Cannot lock configuration at $CONFIG_DIR"
    validate_profile

    if [[ "${skip_download}" != "true" ]]; then
        # Install binary (mv is atomic and works even if the target is a running
        # executable — the old inode stays alive for the running process).
        chmod +x "${TMP_BINARY}"
        mv -f "${TMP_BINARY}" "${BIN_DIR}/${BINARY_NAME}"
        TMP_BINARY="" # already moved; prevent cleanup trap from deleting it
    fi

    # Write env file — daemon self-registers on first boot
    create_env_template "$profile"

    mkdir -p "$plugins/updates"
    # Retain a one-command override for the next login, including installs
    # without systemd. Never replace a choice already present in the profile.
    if [[ -n ${SAVECRAFT_CACHE_DIR:-} ]] && ! profile_matches '^[[:space:]]*SAVECRAFT_CACHE_DIR=' "$CONFIG_DIR/env"; then
        TMP_ENV=$(mktemp "$CONFIG_DIR/.env.XXXXXXXX")
        cat "$CONFIG_DIR/env" >"$TMP_ENV"
        local encoded=$plugins
        if [[ $plugins == *[[:space:]] || $plugins == *\"* || $plugins == *\\* ]]; then
            encoded=$(sed -E 's/["\\]/\\&/g' <<<"$plugins")
            encoded="\"$encoded\""
        fi
        printf '\nSAVECRAFT_CACHE_DIR=%s\n' "$encoded" >>"$TMP_ENV"
        mv -T "$TMP_ENV" "$CONFIG_DIR/env"
        TMP_ENV=""
    fi
    export SAVECRAFT_CACHE_DIR="$plugins"

    local daemon_version
    daemon_version="$("${BIN_DIR}/${BINARY_NAME}" version 2>&1 || true)"
    if [[ $skip_download == true ]]; then
        ok "Binary up to date (${daemon_version:-${BINARY_NAME}})"
    else
        ok "Installed ${daemon_version:-${BINARY_NAME}}"
    fi

    # Keep both profiles locked until the service accepts the migration.
    # A customized login unit can refuse replacement and still need its env.
    if [[ "${no_service}" == "false" ]]; then
        status_port=$(setting SAVECRAFT_STATUS_PORT "${SAVECRAFT_STATUS_PORT:-}")
        status_port=${status_port:-9182}
        [[ $status_port =~ ^[0-9]{1,5}$ ]] || die "Invalid status port"
        ((10#$status_port > 0 && 10#$status_port <= 65535)) || die "Invalid status port"
        export SAVECRAFT_STATUS_PORT="$status_port"
        [[ $daemon_version == "savecraft-daemon "?* ]] || die "Cannot determine installed version"
        register_service
    fi
    if [[ -n ${legacy_fd:-} ]]; then
        local login="$HOME/.config/systemd/user"
        local unit="$BINARY_NAME.service"
        if [[ $no_service == false ]] || {
            [[ ! -e $login/$unit && ! -L $login/$unit ]] \
                && [[ ! -e $login/default.target.wants/$unit && ! -L $login/default.target.wants/$unit ]]
        }; then
            retire_legacy_credentials "$legacy_dir/env"
        fi
        exec {legacy_fd}<&-
    fi
    exec {profile_fd}<&-

    # Startup may itself need to register under the profile lock.
    if [[ $no_service == false ]]; then
        info "Starting daemon..."
        systemctl --user restart "${BINARY_NAME}.service" || die "Failed to restart daemon. Check the service locally. Keep system logs and pairing links private. Preview sanitized diagnostics with ~/.local/bin/$BINARY_NAME diagnostics."
        wait_for_link "http://localhost:$status_port" "${daemon_version#savecraft-daemon }" \
            || die "Daemon did not register and become ready at $daemon_version. Check the service locally. Keep system logs and pairing links private. Preview sanitized diagnostics with ~/.local/bin/$BINARY_NAME diagnostics."
    else
        info "Skipping OS service registration (--no-service)"
    fi

    # Summary
    echo ""
    label '255;218;145' 'Installation files'
    echo ""
    echo "  Daemon:   ${BIN_DIR}/${BINARY_NAME}"
    echo "  Config:   ${CONFIG_DIR}/env"
    echo "  Cache:    ${CACHE_DIR}/"
    echo "  Plugins:  $plugins/"
    echo ""
}

main "$@"
