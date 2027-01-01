#!/usr/bin/env bash
# Public copy comes only from the marked line of an annotated release tag.
set -euo pipefail

preview=false
if [[ ${1:-} == --preview ]]; then
    preview=true
    note=${2:?expected a player-facing note}
else
    tag=${GITHUB_REF_NAME:?}
    [[ $tag =~ ^(daemon|install|plugin-[a-z0-9_-]+)-v[0-9]+(\.[0-9]+)*$ ]]
    ref="refs/tags/$tag"
    # Restore the annotation after the release checkout and verify its target.
    git fetch --no-tags origin "+$ref:$ref"
    [[ $(git rev-parse "$ref^{commit}") == "$GITHUB_SHA" ]]
    kind=$(git cat-file -t "$ref")
    [[ $kind == tag ]] || exit 0
    body=$(git for-each-ref --format='%(contents:body)' "$ref")
    note=$(sed -n 's/^Public notes: //p' <<<"$body")
    [[ -n ${note//[[:space:]]/} ]] || exit 0
fi

# A bare word pair can be prose (win/loss). Check for directory names,
# nested paths and filename punctuation, allowing a sentence-ending period.
directory='\b(assets|cmd|docs|install|internal|libs|plugins|proto|scripts|src|tests)/'
path='[[:alnum:]_.-]+/[[:alnum:]_.-]+/|[0-9_.-][[:alnum:]_.-]*/[[:alpha:]_.-]|/[[:alpha:]]+[0-9]|/[[:alpha:]]*([_-]|[.][[:alnum:]_-])'
private='https?://|www\.|github[.]|gitlab[.]|[@`<>]|#[0-9]+|\b[[:xdigit:]]{7,40}\b|\b(commits?|pull requests?|PRs?|refs/tags)\b'
shopt -s nocasematch
if [[ -z ${note//[[:space:]]/} || $note == *$'\n'* || ${#note} -gt 600 ||
    $note =~ $private || $note =~ $directory || $note =~ $path ]]; then
    echo 'Expected one player-facing line, at most 600 characters, without links, mentions or code references.' >&2
    exit 1
fi
if [[ $preview == true ]]; then
    printf '%s\n' "$note"
    exit 0
fi

role=${DISCORD_RELEASE_ROLE_ID:?configure the opt-in release role}
[[ $role =~ ^[0-9]{17,20}$ ]]
jq -n --arg note "$note" --arg role "$role" '{
    content: ("<@&" + $role + ">"),
    allowed_mentions: {parse: [], roles: [$role]},
    embeds: [{title: "What\u2019s new in Savecraft", description: $note, color: 4991102}]
}' | curl -fsS --url-query 'wait=true' -X POST "$WEBHOOK_URL" -H 'Content-Type: application/json' -d @- \
    | jq -e '.id != null' >/dev/null
