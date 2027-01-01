// Run from the repository root in a release workflow. No implicit action.
import { execFileSync } from 'node:child_process';
import { appendFileSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { checkGate, checksums, metadata, promote, publicKey, publishCandidate, release } from './daemon-assets.mjs';

function command(program, ...args) {
    return execFileSync(program, args, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
}

function temporary(fn) {
    const dir = mkdtempSync(join(tmpdir(), 'daemon-release-'));
    try {
        return fn(dir);
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
}

// Wrangler's unconditional PUT can't reserve a version or compare-and-swap
// the stable pointer. Use R2's S3 interface with the runner's AWS CLI v2.
export function storage(target, account, dir, run = command) {
    if (!/^[a-f0-9]{32}$/.test(account)) throw new Error('Missing R2 account');
    const path = join(dir, 'object');
    function aws(operation, key, ...args) {
        return run('aws', 's3api', operation, '--bucket', target.bucket, '--key', key,
            '--endpoint-url', 'https://' + account + '.r2.cloudflarestorage.com',
            '--region', 'auto', '--output', 'json', ...args);
    }
    return {
        get(key) {
            let result;
            try {
                result = aws('get-object', key, path);
            } catch (error) {
                if (error.stderr?.includes('(NoSuchKey) when calling the GetObject operation')) return null;
                throw error;
            }
            const { ETag } = JSON.parse(result);
            if (!ETag) throw new Error('Missing ETag for ' + key);
            return { etag: ETag, data: readFileSync(path) };
        },
        put(key, data, etag) {
            writeFileSync(path, data);
            aws('put-object', key, '--body', path, ...(etag ? ['--if-match', etag] : ['--if-none-match', '*']));
        },
    };
}

function download(target, dir) {
    const path = join(dir, 'download');
    return name => {
        const status = command('curl', '-sS', '--retry', '3', '--max-time', '120', '-o', path,
            '-w', '%{http_code}', target.origin + '/' + name + '?release=' + process.env.GITHUB_RUN_ID);
        if (status !== '200') throw new Error(name + ' HTTP ' + status);
        return readFileSync(path);
    };
}

export function prepare(target, revision, dir, keyFile, publicFile) {
    const assets = {};
    for (const name of target.binaries) assets[name] = readFileSync(join(dir, name));
    const sums = join(dir, 'checksums-sha256.txt');
    writeFileSync(sums, checksums(target, assets));
    command('go', 'run', './cmd/savecraft-manifest', '-version', target.version, '-install-url', target.origin,
        '-app-name', target.app, '-checksums', sums, '-public-key', publicFile, '-out', join(dir, 'manifest.json'));
    assets['manifest.json'] = readFileSync(join(dir, 'manifest.json'));
    assets['checksums-sha256.txt'] = readFileSync(sums);
    for (const [name, bytes] of Object.entries(metadata(target, assets, revision))) writeFileSync(join(dir, name), bytes);
    for (const name of ['manifest.json', 'candidate.json']) {
        command('go', 'run', './cmd/savecraft-sign', join(dir, name), keyFile);
    }
}

export function authorize(env) {
    const operators = (env.DAEMON_PROMOTERS ?? '').split(',').map(name => name.trim()).filter(Boolean);
    if (env.GITHUB_EVENT_NAME !== 'workflow_dispatch' || env.GITHUB_REF !== 'refs/heads/main' ||
        !operators.includes(env.GITHUB_ACTOR) || !operators.includes(env.RUN_BY)) {
        throw new Error('Promotion requires an authorized manual run on main');
    }
    const gate = { confirm: env.CONFIRM, candidateSha256: env.CANDIDATE_SHA256, evidence: env.EVIDENCE };
    checkGate(gate);
    return gate;
}

// Earlier workflows could publish on GitHub even if uploading to R2 failed.
// Count these as shipped versions too. Unreleased tags set no floor.
export function githubState(target, run = command) {
    const rows = run('gh', 'api', '--paginate', 'repos/{owner}/{repo}/releases?per_page=100',
        '--jq', '.[] | select(.tag_name | startswith("daemon-v")) | [.tag_name, .draft] | @tsv');
    let state = 'absent';
    for (const row of rows.split('\n').filter(Boolean)) {
        const [tag, draft] = row.split('\t');
        const version = tag.slice('daemon-v'.length);
        if (draft === 'false' && target.compare(version) < 0) throw new Error('Newer GitHub release exists');
        if (target.version === version) state = draft === 'true' ? 'draft' : 'published';
    }
    return state;
}

// Only release a complete draft. A retry may finish uploading an interrupted
// draft, or verify an already published release without announcing it again.
export function githubRelease(tag, previous, assets, state, run = command) {
    return temporary(dir => {
        const gh = (...args) => run('gh', 'release', ...args);
        if (state === 'absent') {
            const start = previous ? ['--notes-start-tag', 'daemon-v' + previous] : [];
            gh('create', tag, '--verify-tag', '--draft', '--title', tag, '--generate-notes', ...start);
        }
        const { isDraft } = JSON.parse(gh('view', tag, '--json', 'isDraft'));
        if (typeof isDraft !== 'boolean' || isDraft === (state === 'published')) {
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
        if (isDraft) gh('edit', tag, '--tag', tag, '--verify-tag', '--draft=false');
        return isDraft;
    });
}

function main(action, env) {
    const target = release(env.ENVIRONMENT, env.VERSION);
    const publicFile = 'internal/signing/signing_key.pub';
    const key = publicKey(readFileSync(publicFile));
    const head = command('git', 'rev-parse', 'HEAD');
    if (action === 'prepare') return prepare(target, head, 'dist', env.SIGNING_KEY_PATH, publicFile);
    temporary(dir => {
        const store = storage(target, env.CLOUDFLARE_ACCOUNT_ID, dir);
        if (action === 'candidate') {
            const assets = Object.fromEntries(target.files.map(name => [name, readFileSync(join('dist', name))]));
            const hash = publishCandidate(target, assets, key, head, store);
            appendFileSync(env.GITHUB_STEP_SUMMARY, 'Candidate ' + target.version + ' SHA256 `' + hash + '`\n');
            return;
        }
        if (action !== 'promote') throw new Error('Expected prepare, candidate or promote');
        const gate = authorize(env);
        const production = target.environment === 'production';
        const tag = 'daemon-v' + target.version;
        const revision = production ? command('git', 'rev-parse', '--verify', 'refs/tags/' + tag + '^{commit}') : null;
        appendFileSync(env.GITHUB_STEP_SUMMARY, [
            'Promotion request', target.environment, target.version, gate.candidateSha256,
            'evidence', gate.evidence, 'operator', env.RUN_BY, '\n',
        ].join(' '));
        const state = production ? githubState(target) : 'absent';
        const { assets, previous } = promote(target, gate, key, revision, store, download(target, dir), state === 'published');
        if (production && githubRelease(tag, previous, assets, state)) {
            appendFileSync(env.GITHUB_OUTPUT, 'tag=' + tag + '\nrevision=' + revision + '\n');
        }
    });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) main(process.argv[2], process.env);
