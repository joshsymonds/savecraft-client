#!/usr/bin/env bash
# Local git and a recording curl stand-in. No Discord or GitHub traffic.
set -euo pipefail
script=$(cd "$(dirname "$0")" && pwd)/announce-release.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
git init -q upstream
cd upstream
git config user.email test@example.org
git config user.name Test
git config tag.gpgSign false
git -c commit.gpgSign=false commit --allow-empty -qm 'Internal subject' -m 'Public notes: Not a tag.'
note='You can now connect your save from the game menu.'
git tag -am 'Internal' -m "Public notes: $note
Internal details" daemon-v1.0.0
git tag install-v1.0.0
git tag -am 'Maintenance' plugin-magic-v1.2.3
git tag -am 'Internal' -m 'Public notes: @everyone' plugin-sdv-v1.0.0
cd ..
git clone -q --no-tags upstream runner
cd runner
cat >"$tmp/curl" <<'MOCK'
#!/usr/bin/env bash
cat >post.json
echo '{"id":"1"}'
MOCK
chmod +x "$tmp/curl"
export PATH="$tmp:$PATH" WEBHOOK_URL=offline DISCORD_RELEASE_ROLE_ID=111111111111111111
GITHUB_SHA=$(git rev-parse HEAD)
export GITHUB_SHA
for tag in install-v1.0.0 plugin-magic-v1.2.3; do
    GITHUB_REF_NAME=$tag bash "$script"
done
if GITHUB_REF_NAME=plugin-sdv-v1.0.0 bash "$script" 2>/dev/null; then exit 1; fi
if GITHUB_REF_NAME=daemon-v1.0.0 GITHUB_SHA=wrong bash "$script"; then exit 1; fi
if bash "$script" --preview 'https://example.org' 2>/dev/null; then exit 1; fi
[[ $(bash "$script" --preview "$note") == "$note" ]]
[[ ! -f post.json ]]
GITHUB_REF_NAME=daemon-v1.0.0 bash "$script"
jq -e --arg role "$DISCORD_RELEASE_ROLE_ID" --arg note "$note" '
    .content == ("<@&" + $role + ">") and
    .allowed_mentions == {parse: [], roles: [$role]} and
    .embeds[0].description == $note and .embeds[0].url == null
' post.json >/dev/null
