# Player-facing release notes

For an authorized release, compare the shipped changes and tests with the last production release of that component. If players will notice something worth a notification, describe what they can now do in one or two sentences. Name the game where relevant. Leave out links, code references, mentions, and internal details. Omit notes for maintenance and avoid duplicate announcements across components.

- For plugins, use `PUBLIC_NOTES="...your note..." just release-plugin <game> <version>`. Keep the normal release command without the variable for quiet releases.
- For desktop or installer releases, put a single `Public notes: ` line in the annotated tag body, separated from the subject by a blank line. Preview the text with `bash scripts/announce-release.sh --preview "$note"`.

Only marked notes reach Discord. Each one notifies the opt-in release role in #changelog. Delivery uses the repository variable `DISCORD_RELEASE_ROLE_ID` and secret `DISCORD_CHANGELOG_WEBHOOK`. Do not send another ping manually.
