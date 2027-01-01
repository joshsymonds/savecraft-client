# Client distribution infrastructure

The hosted Savecraft product is proprietary and lives outside this repository.
This document covers the public client's release and distribution surfaces.

## Distribution Worker

[`install/worker`](../install/worker/) is the repository's sole hosted
exception. It serves the installer entry point and publishes client artifacts
through Cloudflare. It does not parse or store game saves.

The install bucket remains private. The Worker mediates reads for installer,
daemon, tray, Windows setup, signature, checksum, and update-manifest artifacts.

## Release workflows

The workflows under [`.github/workflows`](../.github/workflows/) have separate
release namespaces:

| Component | Tag | Workflow |
|---|---|---|
| Daemon, tray, Windows setup candidate | `daemon-v*` | `deploy-daemon.yml` |
| Desktop stable downloads and production GitHub release | Manual dispatch on main | `promote-daemon.yml` |
| Installer and distribution Worker | `install-v*` | `deploy-install.yml` |
| Parser plugin | `plugin-{game_id}-v*` | `deploy-plugin.yml` |

Staging versions use the CI run number and commit; production versions come
from component tags.

## Daemon artifacts

The daemon workflow cross-compiles Linux, macOS, and Windows binaries, builds
the Windows tray and setup executable, signs release artifacts, emits checksums, and uploads
a signed daemon update manifest. The self-updater verifies the manifest and
artifact signatures before replacing a binary.

### Prepare the channels

A daemon tag creates a public, version-addressable candidate only. Main does
the same for staging. Neither changes ordinary downloads, creates a GitHub
release or announces anything. The separate installer workflow still delivers
the distribution Worker and curl script. Its setup readiness check uses stable
downloads. Never point that check at an unpromoted candidate.

| Channel | Version | Install origin | R2 bucket | App |
|---|---|---|---|---|
| production | `X.Y.Z` from `daemon-vX.Y.Z` | `https://install.savecraft.gg` | `savecraft-install` | `savecraft` |
| staging | `0.0.0-dev.RUN.7hex` | `https://staging-install.savecraft.gg` | `savecraft-install-staging` | `savecraft-staging` |

Drain any older publication jobs before using these workflows. Only
`joshsymonds`, the repository owner, operates promotion. No new environments,
reviewers, repository settings or credentials are needed. Keep the existing
Windows signing environment. Signing steps read the Ed25519 key in memory.
Only the storage steps receive the existing Actions secrets
`CLOUDFLARE_ACCOUNT_ID` and `CLOUDFLARE_API_TOKEN`. Production publication
uses the job's built-in GitHub token. The Cloudflare token is shared, so
review changes to both scripts and workflows as privileged code.

CI installs the release-only lockfile in `scripts/daemon-storage`. The release script uses its
Wrangler `getPlatformProxy` with remote bindings enabled, persistence off and
a temporary config containing only the selected remote R2 binding. It
disposes the session and removes the config. Ordinary Worker development
stays local. No Worker deployment is part of a daemon release. Before any
write, R2 must already contain a signed manifest matching the channel and
the bytes served over public HTTPS. Before cutover this is the stable legacy
pair. Afterward it is the selector's immutable pair so interrupted legacy
copies can be repaired. An empty local fallback, missing Wrangler, rejected
preview session, unavailable origin or mismatched bytes means **hold**.
Never substitute an unconditional upload or put credentials on a workstation.

### Candidate and private approval

1. For an authorized candidate, compare with the last shipped desktop release
   and follow [the tag notes convention](../AGENTS.md). A production daemon
   tag or an eligible staging main push runs **Deploy Daemon**. Wait for the
   test, build, signing and candidate gates. Candidate builds stay quiet.
   Only the first successful production publication delivers a marked
   tag note. An unmarked tag, staging promotion or retry stays quiet.
2. Record the successful summary's exact channel, version, full source commit
   and SHA256 of the literal signed `candidate.json` bytes. Under
   `/daemon/v{version}/` the detached Ed25519 `candidate.json.sig` reserves
   the inventory first. The receipt is written last. CI checks all files
   through unauthenticated HTTPS at that channel's origin, without redirects,
   including reused objects. A failed job is insufficient even if the receipt
   exists.
3. Check the receipt signature with the pinned release key. Its `version`,
   `revision`, `manifestSha256`, `setupSha256` and `checksumsSha256` bind
   the exact commit and bytes of `manifest.json`, `setup.json` and
   `checksums-sha256.txt`. The manifest binds channel-specific versioned
   platform and tray URLs, hashes and signature URLs. Versioned setup
   metadata contains `version` and `sha256` of the Authenticode-signed
   setup executable. Keep all versioned files for existing installations.
4. Test only that verified candidate through the private fleet controls.
   Use authenticated update offers and keep the manifest's daemon URL,
   signature URL and hash for older clients. New clients verify the signed
   versioned manifest at their configured install origin. Ordinary downloads
   remain stable throughout testing.
5. Immediately before **each** dispatch, check the current private fleet
   decision. Require prior approval for **both Windows and Linux at 100%**,
   no pause or unresolved health issue, and an exact match for channel,
   version, full source revision and receipt SHA256. Record the private
   decision revision, check time and a new public-safe opaque reference
   privately. The public workflow relies on the owner's attestation and
   cannot query private state. Cancel queued runs on a freeze.

### Promote and recover

In Actions choose **Promote Daemon**, **Run workflow**, branch **main**.
Use the following inputs. All are public. Never include private evidence,
reports, identities, URLs or credentials.

| Input | Value |
|---|---|
| `environment` | Approved channel, `production` or `staging` |
| `version` | Exact bare candidate version from the summary |
| `revision` | Candidate source commit, 40 lowercase hex digits, also the peeled daemon tag commit for production |
| `candidate_sha256` | The approved channel and revision's receipt digest, 64 lowercase hex digits |
| `evidence` | Unix seconds of the fresh private check, a hyphen, then the new opaque ID (6–80 ASCII letters, digits, dots, underscores or hyphens starting with a letter or digit) |
| `confirm` | Type `PROMOTE` to attest the above checks still hold |

Both actor and triggering actor must be `joshsymonds`. The check expires
after 15 minutes, including queue time. Each bucket consumes the ID once
with a conditional creation under `channels/approvals/` keyed by its SHA256.
Use a **new dispatch with a fresh private check and ID** for every retry.
GitHub's Re-run action is blocked. Changing just the timestamp cannot reuse
a consumed ID.

Promotion compares R2 with public HTTPS again and validates every signature,
hash, platform, origin and the approved source revision. It never rebuilds
or signs. Runs serialize per bucket. Numeric versions or staging run numbers
must move forward. Each write uses create-if-absent or the observed ETag.
A single conditional write of `channels/daemon.json` selects the version
for selector-aware Workers, including curl key injection and all aliases.
Separate requests spanning the switch may need a retry after a signature
mismatch. Older Workers serve compatibility copies, updated after the
selector. Production alone publishes a normal GitHub release after checking
stable downloads and verifying the draft assets byte for byte.

* Resume an interrupted candidate job with the original build artifacts.
  Identical objects are reused. A different build, including a new Windows
  timestamp, requires a higher version.
* After a selector write treat the version as live. With fresh approval
  dispatch the same revision and digest to repair missing compatibility
  copies or finish a draft. Published retries only verify GitHub assets.
* On a failed precondition, recheck the current release. Never force an
  overwrite, remove a version or move stable backwards. A freeze after
  promotion can stop further offers. Fix public downloads with a higher
  signed version.
* For local checks use Node 22.19 or newer and the project Go toolchain. Run
  `npm ci --ignore-scripts --no-audit --no-fund --prefix scripts/daemon-storage`,
  `node --test scripts/daemon-assets.test.mjs`,
  `npm ci --ignore-scripts --no-audit --no-fund --prefix install/worker`
  and `just test-install-worker`.
  Tests use synthetic keys, mocked HTTPS and GitHub, and ephemeral local R2.
  No release credentials are needed.

### Windows x64

Install WiX 5.0.2, `llvm-rc` and either `llvm-cvtres` or MinGW
`windres` before running `just build-windows` on Windows. The build
links the current WiX layout fingerprints and Windows file version
into both executables. The fingerprints cover the maintenance sequence
for the normal package and the temporary conversion package. To reuse
them for a cross-build, supply the output of `bash install/windows/layout.sh`
from the same Windows source revision as `SAVECRAFT_MSI_LAYOUT`.
Sign the executables before `just build-msi`. Then `just build-setup` embeds the MSI and an as-invoker manifest.
Authenticode covers the final setup executable, including its MSI resource.
Only the setup executable is distributed as the installer.

For an older registration, setup checks the current user, component layout,
installed paths and login entries. It uses a temporary copy of the incoming
package to apply a [small update](https://learn.microsoft.com/en-us/windows/win32/msi/applying-small-updates-by-reinstalling-the-product)
through Windows Installer. The installed images stay pinned during this step.
After confirming the new PackageCode and scoped removal feature, setup runs
the ordinary major upgrade. Repeating setup resumes from the registered state.
The same executable supplies source media for repair. If an installed
component has a newer Go release, setup uses [missing-only installation](https://learn.microsoft.com/en-us/windows/win32/msi/reinstallmode)
and refreshes only its sibling. This also protects older builds without a
Windows file version. An older installer cannot safely launch setup from a
newer daemon that predates the current maintenance protocol. In this case
setup stops before changing the registration. Ship a higher version than
every previous public daemon and use that signed installer.

In a clean disposable Windows x64 VM with the loopback CI fixtures,
`python tests/windows/test_msi_setup.py --disposable --before-login`
stages the conversion and removal check. Sign out, sign back in as the
same user and run `python tests/windows/test_msi_install.py --after-login`.
Hosted single-session jobs only replay the login commands.

### First cutover from MSI-only production

1. Leave the existing Worker and MSI route in place. Drain installer jobs
   and hold the production installer tag. The old Worker already serves
   versioned files, so test the candidate without changing stable or
   shipping an interim release.
2. Complete private fleet approval and the explicit daemon promotion above.
   Promotion copies the stable setup executable before writing
   `daemon/setup.json` and checks both downloads. The old Worker continues
   to route Windows browsers to the MSI until the Worker cutover.
3. After promotion succeeds, verify stable `/daemon/setup.json` names the
   approved version and setup hash. Require HTTP 200 and that hash for both
   `/daemon/<app>-setup.exe` and `/daemon/v{version}/<app>-setup.exe`.
   Only then proceed with a separately authorized installer release. Keep
   its stable readiness check intact. For staging, rerun a timed-out
   installer job only after the equivalent staging promotion.
4. Verify the Windows browser route and previous MSI links redirect to the
   stable setup and its bytes match the checksum. Keep setup available
   through pauses. Serving a historical MSI can stop unrelated processes.

## Plugin artifacts

The plugin workflow builds only public client halves. For WASM games it signs
and uploads `parser.wasm`; mod-only games publish metadata and their separately
packaged in-game mod. `cmd/plugin-registry` produces `client-manifest.json`.

After per-game publication, the workflow downloads every current client
descriptor, composes the complete aggregate, writes its bytes once, signs those
literal bytes, and uploads the same file as `plugins/manifest.json` with its
detached signature. The daemon pins download URLs to the configured server
origin.

## Protocol generation

Go protobuf output is generated by the pinned Buf plugin in `buf.gen.yaml`.
RimWorld C# output is generated with protoc from the Nix/devenv toolchain. CI
runs both recipes and requires a clean diff, preventing generator drift.

## Signing key

Release workflows receive the Ed25519 private key from GitHub Actions secrets.
Only the public key is checked into the repository. Unsigned or modified
manifests, parser modules, and daemon artifacts are rejected by the client.
