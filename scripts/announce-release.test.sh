#!/usr/bin/env bash
# Local git and a recording curl stand-in. No Discord or GitHub traffic.
set -euo pipefail
# Pre-push can point Git at the invoking worktree even after cd. Keep
# fixture commits, tags and configuration inside the temporary repositories.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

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
cat >"$(mktemp post.XXXXXXXX)"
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
for prose in 'You can now see your win/loss record in Magic.' 'Compare before/after scores for the first 1/2 of the season.' 'You can now compare wins/losses.'; do
    [[ $(bash "$script" --preview "$prose") == "$prose" ]]
done
for invalid in 'See example.org/help' '@everyone' 'See scripts/announce-release.sh' \
    'See src/main' 'See foo/bar/baz' 'See refs/tags' 'See game/main.go' 'See win/loss in #123'; do
    if bash "$script" --preview "$invalid" 2>/dev/null; then exit 1; fi
done
shopt -s nullglob
posts=(post.*)
((${#posts[@]} == 0))
GITHUB_REF_NAME=daemon-v1.0.0 bash "$script"
posts=(post.*)
((${#posts[@]} == 1))
jq -e --arg role "$DISCORD_RELEASE_ROLE_ID" --arg note "$note" '
    .content == ("<@&" + $role + ">") and
    .allowed_mentions == {parse: [], roles: [$role]} and
    .embeds[0].description == $note and .embeds[0].url == null
' "${posts[0]}" >/dev/null
