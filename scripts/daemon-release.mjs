// Run from the repository root in a release workflow. No implicit action.
import { createPrivateKey, sign } from 'node:crypto';
import { execFileSync } from 'node:child_process';
import { appendFileSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { checkGate, checksums, metadata, promote, publicKey, publishCandidate, release } from './daemon-assets.mjs';
import { withRemote } from './daemon-r2.mjs';

function command(program, ...args) {
    const env = { ...process.env };
    delete env.CLOUDFLARE_API_TOKEN;
    delete env.CLOUDFLARE_ACCOUNT_ID;
    if (program !== 'gh') delete env.GH_TOKEN;
    return execFileSync(program, args, { env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
}

function temporary(fn) {
    const dir = mkdtempSync(join(tmpdir(), 'daemon-release-'));
    try {
        return fn(dir);
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
}

export function download(target, request = fetch) {
    return async name => {
        const url = new URL('/' + name, target.origin);
        if (url.protocol !== 'https:' || url.origin !== target.origin) throw new Error('Wrong install origin');
        const response = await request(url, {
            credentials: 'omit', redirect: 'error', cache: 'no-store', signal: AbortSignal.timeout(120000),
        });
        if (response.status !== 200) throw new Error(name + ' HTTP ' + response.status);
        return Buffer.from(await response.arrayBuffer());
    };
}

// Go's Ed25519 private key is the 32-byte seed followed by the public key.
// Keep it in memory, including on Windows where /dev/stdin is unavailable.
export function signFiles(files, encoded) {
    const bytes = Buffer.from(encoded ?? '', 'base64');
    if (bytes.length !== 64 || !files.length) throw new Error('Missing release key or files');
    const key = createPrivateKey({ format: 'jwk', key: {
        kty: 'OKP', crv: 'Ed25519', d: bytes.subarray(0, 32).toString('base64url'),
        x: bytes.subarray(32).toString('base64url'),
    } });
    for (const path of files) writeFileSync(path + '.sig', sign(null, readFileSync(path), key));
}

export function prepare(target, revision, dir, signingKey, publicFile) {
    const assets = {};
    for (const name of target.binaries) assets[name] = readFileSync(join(dir, name));
    const sums = join(dir, 'checksums-sha256.txt');
    writeFileSync(sums, checksums(target, assets));
    command('go', 'run', './cmd/savecraft-manifest', '-version', target.version, '-install-url', target.origin,
        '-app-name', target.app, '-checksums', sums, '-public-key', publicFile, '-out', join(dir, 'manifest.json'));
    assets['manifest.json'] = readFileSync(join(dir, 'manifest.json'));
    assets['checksums-sha256.txt'] = readFileSync(sums);
    for (const [name, bytes] of Object.entries(metadata(target, assets, revision))) writeFileSync(join(dir, name), bytes);
    signFiles([join(dir, 'manifest.json'), join(dir, 'candidate.json')], signingKey);
}

const owner = 'joshsymonds';

export function authorize(env) {
    if (env.GITHUB_EVENT_NAME !== 'workflow_dispatch' || env.GITHUB_REF !== 'refs/heads/main' ||
        env.GITHUB_REPOSITORY_OWNER !== owner || env.GITHUB_ACTOR !== owner || env.RUN_BY !== owner ||
        env.GITHUB_RUN_ATTEMPT !== '1') {
        throw new Error('Promotion requires a fresh owner dispatch on main');
    }
    const gate = {
        confirm: env.CONFIRM, candidateSha256: env.CANDIDATE_SHA256, revision: env.REVISION, evidence: env.EVIDENCE,
    };
    checkGate(gate);
    return gate;
}

// Earlier workflows could publish on GitHub even if uploading to R2 failed.
// Count these as shipped versions too. Unreleased tags set no floor.
export function githubState(target, run = command) {
    const rows = run('gh', 'api', '--paginate', 'repos/{owner}/{repo}/releases?per_page=100',
        '--jq', '.[] | select(.tag_name | startswith("daemon-v")) | [.tag_name, .draft, .prerelease] | @tsv');
    let state = 'absent';
    for (const row of rows.split('\n').filter(Boolean)) {
        const [tag, draft, prerelease] = row.split('\t');
        const version = tag.slice('daemon-v'.length);
        if (draft === 'false' && target.compare(version) < 0) throw new Error('Newer GitHub release exists');
        if (target.version === version) {
            if (prerelease !== 'false') throw new Error('Unexpected GitHub prerelease');
            state = draft === 'true' ? 'draft' : 'published';
        }
    }
    return state;
}

// Only release a complete draft. A retry may finish uploading an interrupted
// draft, or verify an already published release without announcing it again.
export function githubRelease(tag, previous, assets, state, gate, run = command) {
    return temporary(dir => {
        const gh = (...args) => run('gh', 'release', ...args);
        if (state === 'absent') {
            const start = previous ? ['--notes-start-tag', 'daemon-v' + previous] : [];
            gh('create', tag, '--verify-tag', '--draft', '--title', tag, '--generate-notes', ...start);
        }
        const { isDraft, isPrerelease } = JSON.parse(gh('view', tag, '--json', 'isDraft,isPrerelease'));
        if (isPrerelease !== false || typeof isDraft !== 'boolean' || isDraft === (state === 'published')) {
            throw new Error('GitHub release changed during promotion');
        }
        if (isDraft) {
            const files = [];
            for (const [name, bytes] of Object.entries(assets)) {
                const path = join(dir, name);
                writeFileSync(path, bytes);
                files.push(path);
            }
            gh('upload', tag, ...files, '--clobber');
        }
        const downloaded = join(dir, 'verified');
        gh('download', tag, '--dir', downloaded);
        if (readdirSync(downloaded).length !== Object.keys(assets).length ||
            Object.entries(assets).some(([name, bytes]) => !bytes.equals(readFileSync(join(downloaded, name))))) {
            throw new Error('GitHub assets differ from approved candidate');
        }
        if (isDraft) {
            checkGate(gate);
            gh('edit', tag, '--tag', tag, '--verify-tag', '--draft=false');
        }
        return isDraft;
    });
}

async function main(action, env) {
    const signingKey = env.SIGNING_KEY;
    delete env.SIGNING_KEY;
    if (action === 'sign') return signFiles(process.argv.slice(3), signingKey);
    const target = release(env.ENVIRONMENT, env.VERSION);
    const publicFile = 'internal/signing/signing_key.pub';
    const key = publicKey(readFileSync(publicFile));
    const head = command('git', 'rev-parse', 'HEAD');
    if (action === 'prepare') return prepare(target, head, 'dist', signingKey, publicFile);
    const production = target.environment === 'production';
    const tag = 'daemon-v' + target.version;
    const served = download(target);
    if (action === 'candidate') {
        const ref = production ? 'refs/tags/' + tag : 'refs/heads/main';
        if (env.GITHUB_EVENT_NAME !== 'push' || env.GITHUB_REF !== ref || env.GITHUB_SHA !== head) {
            throw new Error('Candidate requires the matching push revision');
        }
        const assets = Object.fromEntries(target.files.map(name => [name, readFileSync(join('dist', name))]));
        const hash = await withRemote(target, key, served, store =>
            publishCandidate(target, assets, key, head, store, served));
        appendFileSync(env.GITHUB_STEP_SUMMARY,
            `Verified ${target.environment} ${target.version} revision ${head} candidate.json SHA256 ${hash}\n`);
        return;
    }
    if (action !== 'promote') throw new Error('Expected sign, prepare, candidate or promote');
    const gate = authorize(env);
    if (production && gate.revision !== command('git', 'rev-parse', '--verify', 'refs/tags/' + tag + '^{commit}')) {
        throw new Error('Production tag differs from approved revision');
    }
    appendFileSync(env.GITHUB_STEP_SUMMARY, [
        'Promotion request', target.environment, target.version, gate.revision, gate.candidateSha256,
        'evidence', gate.evidence, 'operator', env.RUN_BY, '\n',
    ].join(' '));
    if (production && !env.GH_TOKEN) throw new Error('Missing release authorization');
    const state = production ? githubState(target) : 'absent';
    const token = env.GH_TOKEN;
    delete env.GH_TOKEN;
    const { assets, previous } = await withRemote(target, key, served, store =>
        promote(target, gate, key, store, served, state === 'published'));
    if (production) {
        checkGate(gate);
        env.GH_TOKEN = token;
        if (githubRelease(tag, previous, assets, state, gate)) {
            appendFileSync(env.GITHUB_OUTPUT, 'published=true\n');
        }
    }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
    try {
        await main(process.argv[2], process.env);
    } catch {
        // Never print SDK errors, subprocess output or request headers in CI.
        console.error('Daemon release failed. Hold rollout and verify approval, remote access and served bytes.');
        process.exit(1);
    }
}
