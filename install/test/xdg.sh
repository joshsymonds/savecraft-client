#!/usr/bin/env bash
# Reuse startup.sh's signed fixture and isolated download stub.
set -euo pipefail
installer=$1
export HOME="$2/Deck User XDG"
export XDG_CONFIG_HOME="$HOME/new" XDG_DATA_HOME="$HOME/data" XDG_CACHE_HOME="$HOME/cache"
target=$XDG_CONFIG_HOME/savecraft/env
legacy=$HOME/.config/savecraft/env
mkdir -p "${legacy%/*}"

# One-command overrides must survive a second install without the override.
for suffix in 'Plugin Cache ' 'Plugin "quoted" \folder'; do
    SAVECRAFT_CACHE_DIR="$HOME/$suffix" bash "$installer" --no-service
    rmdir "$HOME/$suffix/updates"
    env -u SAVECRAFT_CACHE_DIR bash "$installer" --no-service
    [[ -d "$HOME/$suffix/updates" && ! -e "$HOME/Plugin Cache" ]]
    rm "$target"
done

# A migrated EnvironmentFile must leave the unit's XDG_CONFIG_HOME in effect.
export SAVECRAFT_CACHE_DIR="$HOME/other"
printf 'XDG_CONFIG_HOME=%s/.config\nSAVECRAFT_CACHE_DIR="%s/Chosen Cache"\nEXTRA=keep\n' "$HOME" "$HOME" >"$legacy"
bash "$installer" --no-service
if grep -q 'XDG_CONFIG_HOME' "$target"; then exit 1; fi
grep -Fxq 'EXTRA=keep' "$target"
grep -Fxq "XDG_CONFIG_HOME=$HOME/.config" "$legacy"
[[ -d "$HOME/Chosen Cache/updates" && ! -e "$HOME/other" ]]

# Registered profiles take precedence over the install-time override.
for suffix in 'Saved Cache ' 'Plugin \"Cache\"'; do
    rm "$target"
    printf 'SAVECRAFT_AUTH_TOKEN=fixture\nSAVECRAFT_SOURCE_UUID=source-a\nSAVECRAFT_CACHE_DIR="%s/%s"\n' "$HOME" "$suffix" >"$legacy"
    bash "$installer" --no-service
    grep -Fxq "SAVECRAFT_CACHE_DIR=\"$HOME/$suffix\"" "$target"
    grep -Fxq 'SAVECRAFT_AUTH_TOKEN=fixture' "$target"
done
[[ -d "$HOME/Saved Cache /updates" && ! -e "$HOME/Saved Cache" ]]
[[ -d "$HOME/Plugin \"Cache\"/updates" && ! -e "$HOME/Plugin \\\"Cache\\\"" && ! -e "$HOME/other" ]]
