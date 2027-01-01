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

Before use, protect main and the daemon tag namespace, prevent tag edits,
and drain old publication jobs. For each channel configure GitHub environments
with the following access.

* Restrict `daemon-candidate-<channel>` to production daemon tags or staging
  main respectively. Provide `DAEMON_CANDIDATE_ACCESS_KEY_ID` and
  `DAEMON_CANDIDATE_SECRET_ACCESS_KEY` for that bucket. Keep the existing
  signing secrets and Windows signing gate.
* Restrict `daemon-promotion-<channel>` to main. Require a release reviewer,
  prevent self-review and disable bypass. Set the environment variable
  `DAEMON_PROMOTERS` to comma-separated authorized GitHub logins. Both the
  dispatcher and anyone rerunning must be on this list. Keep
  `DAEMON_PROMOTION_ACCESS_KEY_ID` and `DAEMON_PROMOTION_SECRET_ACCESS_KEY`
  in this protected environment only.
* Both jobs use `CLOUDFLARE_ACCOUNT_ID` and separate R2 S3 credentials with
  object read/write access to the selected bucket. The runner needs AWS CLI
  v2 with conditional PutObject support. The candidate script only creates
  missing objects under its version prefix. Promotion alone updates aliases
  and the channel selector. Bucket credentials can have wider rights, so review
  changes to the workflows and scripts and restrict access accordingly.

### Candidate and private approval

1. Compare changes and tests with the last **shipped** desktop version.
   Follow [the release notes convention](../AGENTS.md) on the annotated
   production tag and preview any marked note. Leave maintenance quiet.
2. Wait for all build and test gates and the candidate job. Keep its summary
   SHA256. Under `/daemon/v{version}/` the last file written is `candidate.json`.
   Verify its raw detached Ed25519 `.sig` with the pinned release key and hash
   the literal JSON bytes. It binds `version`, source commit `revision`, and
   the lowercase SHA256 hashes `manifestSha256`, `setupSha256` and
   `checksumsSha256` of `manifest.json`, `setup.json` and `checksums-sha256.txt`.
   The signed manifest keeps the platform and tray maps, versioned URLs and
   detached signatures. Setup metadata contains `version` and `sha256` of
   the Authenticode-signed setup executable. Retain all versioned files for
   installed versions, maintenance and repairs.
3. Use the private rollout controls to test that exact candidate. Only send
   authenticated update offers for a completed, verified version. Keep the
   daemon URL, signature URL and hash from its manifest for older clients.
   New clients fetch the signed versioned manifest at their own install origin.
   Stop on a freeze, missing evidence or unresolved health issues.
4. Immediately before dispatch **and again at environment review**, check
   the current private decision. Require approval for both Windows and Linux
   at 100%, no hold, and matching channel, version, candidate digest and
   evidence. Record the decision revision privately. The public workflow
   relies on operator attestation and protected review. It cannot query
   private state. Reject stale requests and cancel queued runs after a freeze.
   Repeat these checks on every retry.

### Promote and recover

Run **Promote Daemon** on main with `environment`, bare `version`,
`candidate_sha256` (64 lowercase hex digits), `evidence` and `confirm` set
to `PROMOTE`. Evidence is a public-safe opaque approval reference of 6–96
ASCII letters, digits, dots, underscores or hyphens starting with a letter
or digit. Inputs and summaries are public. Keep private reports, identities,
URLs and credentials out of them.

The job downloads the candidate from R2 and checks the install origin serves
the same bytes. It verifies the signed receipt, production tag commit,
manifest, complete platform set, origins, signatures, checksums and installer.
It never rebuilds or signs. Promotions serialize per bucket and compare
numeric production versions or staging run numbers. A single conditional
write of `channels/daemon.json` switches the Worker, including curl key
injection, unversioned binaries, signatures, manifest and setup. Separate
requests spanning the switch may need a retry if a signature check fails.
Legacy Workers use the compatibility copies, updated after the switch.
The job checks all stable downloads before publishing the verified GitHub
draft. Only a newly published production release runs the existing marked
notes script.

* For an interrupted candidate, rerun the failed candidate job with the
  original build artifacts. Equal files are reused. A different build,
  including a new Windows timestamp, needs a higher version.
* If promotion fails after the selector write, treat the version as live.
  Recheck approval and retry the same digest to finish copies, downloads
  and any draft. Previously published retries stay quiet, including after
  ambiguous notification failures. Do not send a second ping.
* On a precondition failure, read the current release again. Never force
  an overwrite, remove a version or move stable backwards. After promotion,
  a freeze can stop further offers but ordinary downloads already serve the
  promoted release. Fix with a higher signed version.
* For local verification run `node --test scripts/daemon-assets.test.mjs`
  with the project Go toolchain, then `just test-install-worker` with the
  worker dependencies installed. These use temporary keys, mocked services
  and local Worker storage.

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

If a channel still serves the old MSI, explicitly promote the first approved
setup before switching the distribution Worker. Verify the signed
`daemon/<app>-setup.exe` compatibility copy in each environment first.
Rerun the installer deployment if its readiness check timed out. The Windows
browser route and previous MSI links redirect to this object. Verify the
download against the release checksum. Keep the verified setup object available
through any rollout pause. Publish fixes with a higher version. Serving
a historical MSI can stop unrelated processes.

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
