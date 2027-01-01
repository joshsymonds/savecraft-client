import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { generateKeyPairSync, sign } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { checkGate, checksums, confirmRemote, json, metadata, promote, publicKey, publishCandidate, release, sha256 } from './daemon-assets.mjs';
import { authorize, download, githubRelease, githubState, prepare, signFiles } from './daemon-release.mjs';
import { sessionFailure, storage, withRemote, wranglerProxy } from './daemon-r2.mjs';

const { privateKey } = generateKeyPairSync('ed25519');
const jwk = privateKey.export({ format: 'jwk' });
const raw = Buffer.from(jwk.x, 'base64url');
const key = publicKey(raw);
const revision = 'abcdef0' + '1'.repeat(33);
const target = release('production', '2.10.0');
const channel = 'channels/daemon.json';

function signed(t, build = 'build') {
    const assets = {};
    const platforms = {};
    const tray = {};
    for (const name of t.binaries) {
        assets[name] = Buffer.from(name + t.version + build);
        if (name === t.installer) continue;
        assets[name + '.sig'] = sign(null, assets[name], privateKey);
        const platform = name.match(/(linux|darwin|windows)-(amd64|arm64)/)[0];
        const url = t.origin + '/' + t.prefix + name;
        (name.includes('-tray-') ? tray : platforms)[platform] = {
            url, signatureUrl: url + '.sig', sha256: sha256(assets[name]),
        };
    }
    assets['checksums-sha256.txt'] = checksums(t, assets);
    assets['manifest.json'] = json({
        version: t.version, platforms, tray,
        ed25519PublicKey: key.export({ type: 'spki', format: 'der' }).toString('base64'),
    });
    return reseal(t, assets);
}

function reseal(t, assets) {
    Object.assign(assets, metadata(t, assets, revision));
    for (const name of ['manifest.json', 'candidate.json']) {
        assets[name + '.sig'] = sign(null, assets[name], privateKey);
    }
    return assets;
}

function bucket() {
    const objects = new Map();
    const writes = [];
    return {
        objects, writes,
        get(path) {
            const data = objects.get(path);
            return data ? { data, etag: sha256(data) } : null;
        },
        async put(path, data, etag) {
            await this.before?.(path);
            assert.equal(etag, this.get(path)?.etag ?? null, 'precondition failed');
            objects.set(path, data);
            writes.push(path);
        },
    };
}

let decision = 0;
function evidence(time = Date.now()) {
    return Math.floor(time / 1000) + '-decision_' + ++decision;
}

async function stage(t, store, assets = signed(t)) {
    const served = path => store.objects.get(path);
    const hash = await publishCandidate(t, assets, key, revision, store, served);
    const gate = { candidateSha256: hash, revision, evidence: evidence(), confirm: 'PROMOTE' };
    const apply = (inputs = { ...gate, evidence: evidence() }, download = served) =>
        promote(t, inputs, key, store, download);
    return { gate, assets, apply };
}

test('Go manifest and in-memory signing produce a complete compatible build', async t => {
    const dir = mkdtempSync(join(tmpdir(), 'daemon-test-'));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const priv = Buffer.concat([Buffer.from(jwk.d, 'base64url'), raw]).toString('base64');
    const pub = join(dir, 'test.pub');
    writeFileSync(pub, raw);
    for (const [name, bytes] of Object.entries(signed(target))) {
        if (target.binaries.includes(name)) writeFileSync(join(dir, name), bytes);
    }
    signFiles(target.components.map(name => join(dir, name)), priv);
    prepare(target, revision, dir, priv, pub);
    const assets = Object.fromEntries(target.files.map(name => [name, readFileSync(join(dir, name))]));
    const { apply } = await stage(target, bucket(), assets);
    assert.deepEqual((await apply()).assets, assets);
});

test('tag and main workflows cannot promote, announce or write releases', () => {
    const build = readFileSync('.github/workflows/deploy-daemon.yml', 'utf8');
    assert.match(build, /needs: \[environment, build, build-windows, test, windows-tests\]/);
    assert.match(build, /daemon-release.mjs candidate/);
    assert.doesNotMatch(build, /contents: write|gh release|announce-release|daemon-release.mjs promote|DAEMON_PROMOTION/);
    const manual = readFileSync('.github/workflows/promote-daemon.yml', 'utf8');
    assert.match(manual, /on:\n  workflow_dispatch:/);
    assert.doesNotMatch(manual, /push:|schedule:|workflow_run:|SIGNING_PRIVATE_KEY|build-daemon/);
    assert.match(manual, /cancel-in-progress: false/);
    assert.match(manual, /github.actor == 'joshsymonds' && github.triggering_actor == 'joshsymonds'/);
    assert.match(manual, /github.run_attempt == '1'/);
    assert.doesNotMatch(manual, /DAEMON_PROMOTERS|^    environment:/m);
    assert.match(manual, /if: inputs.environment == 'production' && steps.release.outputs.published == 'true'/);
    assert.ok(manual.includes('GITHUB_REF_NAME="daemon-v$RELEASE_VERSION" GITHUB_SHA="$RELEASE_REVISION" bash scripts/announce-release.sh'));
    for (const workflow of [build, manual]) {
        assert.match(workflow, /npm ci --ignore-scripts/);
        assert.match(workflow, /secrets.CLOUDFLARE_API_TOKEN/);
        assert.doesNotMatch(workflow, /AWS_|ACCESS_KEY|daemon-candidate-|daemon-promotion-|signing_key.priv/);
    }
});

test('dispatch requires fresh owner approval on main with digest and revision', () => {
    const valid = {
        GITHUB_EVENT_NAME: 'workflow_dispatch', GITHUB_REF: 'refs/heads/main', GITHUB_ACTOR: 'joshsymonds',
        RUN_BY: 'joshsymonds', GITHUB_REPOSITORY_OWNER: 'joshsymonds', GITHUB_RUN_ATTEMPT: '1',
        EVIDENCE: evidence(), REVISION: revision, CANDIDATE_SHA256: 'a'.repeat(64), CONFIRM: 'PROMOTE',
    };
    const gate = authorize(valid);
    assert.equal(gate.evidence, valid.EVIDENCE);
    assert.throws(() => checkGate(gate, Date.now() + 901000));
    for (const name of Object.keys(valid)) assert.throws(() => authorize({ ...valid, [name]: '' }));
    for (const change of [
        { GITHUB_EVENT_NAME: 'push' }, { GITHUB_ACTOR: 'test' }, { RUN_BY: 'other' },
        { GITHUB_RUN_ATTEMPT: '2' }, { REVISION: revision.slice(0, 7) }, { GITHUB_REPOSITORY_OWNER: 'fork' },
        { EVIDENCE: evidence() + '\ninput' }, { EVIDENCE: 'https://example.test' }, { EVIDENCE: evidence() + 'a'.repeat(97) },
        { EVIDENCE: evidence(Date.now() - 901000) }, { EVIDENCE: evidence(Date.now() + 5000) },
    ]) assert.throws(() => authorize({ ...valid, ...change }));
});

test('partial candidate resumes with identical bytes only, receipt last, zero stable writes', async () => {
    const store = bucket();
    store.before = path => { if (path.endsWith('setup.json')) throw new Error('interrupted'); };
    await assert.rejects(() => stage(target, store), /interrupted/);
    assert.ok(!store.objects.has(target.prefix + 'candidate.json'));
    delete store.before;
    const count = store.writes.length;
    await assert.rejects(() => stage(target, store, signed(target, 'rebuild')), /Immutable/);
    assert.equal(store.writes.length, count);
    const first = await stage(target, store);
    const second = await stage(target, store);
    assert.equal(first.gate.candidateSha256, second.gate.candidateSha256);
    assert.equal(store.writes.at(-1), target.prefix + 'candidate.json');
    assert.deepEqual(store.writes, target.files.map(name => target.prefix + name));
    await assert.rejects(() => stage(target, store, signed(target, 'other')), /Immutable/);
});

test('reject a conflicting legacy object before filling any holes', async () => {
    const store = bucket();
    store.objects.set(target.prefix + 'manifest.json', Buffer.from('different'));
    await assert.rejects(() => stage(target, store), /Immutable/);
    assert.equal(store.writes.length, 0);
});

test('reject every missing or changed file, wrong approval, revision or served bytes before promotion', async () => {
    const store = bucket();
    const { apply, gate, assets } = await stage(target, store);
    const count = store.writes.length;
    for (const name of target.files) {
        const path = target.prefix + name;
        store.objects.delete(path);
        await assert.rejects(() => apply());
        store.objects.set(path, Buffer.from('altered'));
        await assert.rejects(() => apply());
        store.objects.set(path, assets[name]);
    }
    await assert.rejects(() => apply({ ...gate, candidateSha256: 'f'.repeat(64) }), /differs/);
    await assert.rejects(() => apply({ ...gate, revision: '2'.repeat(40) }), /Inconsistent/);
    await assert.rejects(() => apply(gate, () => Buffer.from('wrong')), /inconsistent/);
    assert.equal(store.writes.length, count);
});

test('reject signed manifest with a different origin, version or platform', async () => {
    for (const change of [
        m => { m.platforms['linux-amd64'].url = 'https://example.test/binary'; },
        m => { m.version = '2.9.0'; },
        m => { delete m.tray['windows-amd64']; },
    ]) {
        const assets = signed(target);
        const m = JSON.parse(assets['manifest.json']);
        change(m);
        assets['manifest.json'] = json(m);
        await assert.rejects(() => stage(target, bucket(), reseal(target, assets)), /Manifest/);
    }
});

test('legacy setup and signed manifest are independent floors, including pre-setup installs', async () => {
    for (const name of ['setup.json', 'manifest.json']) {
        const store = bucket();
        const { apply } = await stage(target, store);
        const newer = signed(release('production', '2.11.0'));
        store.objects.set('daemon/' + name, newer[name]);
        if (name === 'manifest.json') store.objects.set('daemon/' + name + '.sig', newer[name + '.sig']);
        await assert.rejects(() => apply(), /stable/);
        store.objects.set('daemon/' + name, Buffer.from('{}'));
        await assert.rejects(() => apply());
        assert.ok(!store.objects.has(channel));
    }
});

test('interruption at any promotion write resumes without changing candidate or announcing a rollback', async () => {
    const old = signed(release('production', '2.9.9'));
    for (const interrupted of [channel, ...target.files.filter(f => !f.startsWith('candidate')).map(f => 'daemon/' + f)]) {
        const store = bucket();
        for (const f of ['manifest.json', 'manifest.json.sig', 'setup.json']) store.objects.set('daemon/' + f, old[f]);
        const { assets, apply } = await stage(target, store);
        store.before = path => { if (path === interrupted) throw new Error('interrupted'); };
        await assert.rejects(() => apply(), /interrupted/);
        delete store.before;
        assert.equal((await apply()).previous, '2.9.9');
        assert.equal(JSON.parse(store.objects.get(channel)).version, target.version);
        for (const f of target.files) {
            assert.deepEqual(store.objects.get(target.prefix + f), assets[f]);
            if (!f.startsWith('candidate')) assert.deepEqual(store.objects.get('daemon/' + f), assets[f]);
        }
        const count = store.writes.length;
        assert.deepEqual((await apply()).assets, assets);
        assert.equal(store.writes.length, count + 1);
        assert.match(store.writes.at(-1), /^channels\/approvals\//);
    }
});

test('promotion rejects stale and conflicting races, including equal staging runs', async () => {
    for (const [old, next] of [
        [release('production', '2.9.9'), target],
        [release('staging', '0.0.0-dev.9.abcdef0'), release('staging', '0.0.0-dev.10.abcdef0')],
    ]) {
        const store = bucket();
        const a = await stage(old, store);
        const b = await stage(next, store);
        store.before = async path => {
            if (path !== channel) return;
            delete store.before;
            await b.apply();
        };
        await assert.rejects(() => a.apply(), /precondition/);
        await assert.rejects(() => a.apply(), /newer/);
        store.objects.set(channel, json({version: next.version, candidateSha256: '0'.repeat(64)}));
        await assert.rejects(() => b.apply(), /conflict/);
    }
    assert.throws(() => release('production', '0.0.0-dev.10.abcdef0'));
    assert.throws(() => release('production', '1.2.03'));
    assert.throws(() => release('staging', '2.6.0'));
    assert.throws(() => release('staging', '0.0.0-dev.1.abcdef0').compare('0.0.0-dev.1.abcdef1'));
});

test('production cannot regress past a previous independent GitHub release', async () => {
    assert.throws(() => githubState(target, () => 'daemon-v2.10.0\ttrue\ttrue'), /prerelease/);
    assert.throws(() => githubState(target, () => 'daemon-v2.11.0\tfalse'), /Newer/);
    assert.equal(githubState(target, () => 'daemon-v2.9.0\tfalse\ndaemon-v2.11.0\ttrue'), 'absent');
    const store = bucket();
    const { gate } = await stage(target, store);
    await assert.rejects(() => promote(target, gate, key, store, path => store.objects.get(path), true), /published/);
    assert.ok(!store.objects.has(channel));
});

test('failed draft upload is retried, mismatches block publication, published retries stay quiet', () => {
    const assets = signed(target);
    let draft = false;
    let exists = false;
    let broken = true;
    const gh = (program, action, sub, ...args) => {
        assert.equal(program, 'gh');
        if (action === 'api') return exists ? 'daemon-v2.10.0\t' + draft + '\tfalse' : '';
        assert.equal(action, 'release');
        if (sub === 'create') {
            assert.ok(args.includes('--draft') && args.includes('--verify-tag') && args.includes('daemon-v2.9.9'));
            assert.ok(!exists);
            draft = exists = true;
        } else if (sub === 'view') {
            return JSON.stringify({isDraft: draft, isPrerelease: false});
        } else if (sub === 'upload') {
            assert.ok(draft);
            if (broken) throw new Error('interrupted');
            for (const file of args.slice(1, -1)) assert.deepEqual(readFileSync(file), assets[file.split('/').pop()]);
        } else if (sub === 'download') {
            mkdirSync(args.at(-1));
            for (const [name, bytes] of Object.entries(assets)) {
                writeFileSync(join(args.at(-1), name), broken ? 'bad' : bytes);
            }
        } else if (sub === 'edit') {
            assert.ok(draft);
            draft = false;
        } else assert.fail(sub);
    };
    const gate = { revision, candidateSha256: sha256(assets['candidate.json']), confirm: 'PROMOTE', evidence: evidence() };
    const publish = () => githubRelease('daemon-v2.10.0', '2.9.9', assets, githubState(target, gh), gate, gh);
    assert.throws(publish, /interrupted/);
    broken = false;
    gate.evidence = evidence(Date.now() - 901000);
    assert.throws(publish, /expired/);
    assert.equal(draft, true);
    gate.evidence = evidence();
    assert.equal(publish(), true);
    assert.equal(publish(), false);
    broken = true;
    assert.throws(publish, /differ/);
});

test('previous Worker follows setup.json even before its setup alias can be verified', async () => {
    const store = bucket();
    const previous = release('production', '2.9.0');
    const old = signed(previous);
    store.objects.set('daemon/setup.json', old['setup.json']);
    store.objects.set(previous.prefix + previous.installer, old[previous.installer]);
    const { apply, gate, assets } = await stage(target, store);
    const legacyWorker = path => {
        if (path !== 'daemon/' + target.installer) return store.objects.get(path);
        const pointer = JSON.parse(store.objects.get('daemon/setup.json'));
        return store.objects.get('daemon/v' + pointer.version + '/' + target.installer);
    };
    assert.deepEqual(legacyWorker('daemon/' + target.installer), old[target.installer]);
    await apply(gate, legacyWorker);
    assert.deepEqual(legacyWorker('daemon/' + target.installer), assets[target.installer]);
});

test('forward promotion uses a conditional replace and leaves old versioned setup available', async () => {
    const store = bucket();
    const previous = release('production', '2.9.0');
    const old = await stage(previous, store);
    await old.apply();
    const next = await stage(target, store);
    assert.deepEqual(store.objects.get('daemon/setup.json'), old.assets['setup.json']);
    assert.deepEqual(store.objects.get('daemon/manifest.json'), old.assets['manifest.json']);
    assert.equal((await next.apply()).previous, previous.version);
    await assert.rejects(() => old.apply(), /newer/);
    for (const f of previous.files) assert.deepEqual(store.objects.get(previous.prefix + f), old.assets[f]);
});

test('Wrangler local R2 enforces reservations, stale ETags and forward replacement', async t => {
    process.env.CLOUDFLARE_CF_FETCH_ENABLED = 'false';
    process.env.WRANGLER_SEND_METRICS = 'false';
    const proxy = await wranglerProxy({
        configPath: 'install/worker/wrangler.toml', persist: false, remoteBindings: false, envFiles: [],
    });
    t.after(() => proxy.dispose());
    const store = storage(proxy.env.INSTALL);
    const served = async path => (await store.get(path))?.data;
    await assert.rejects(confirmRemote(target, store, key, served), /Unconfirmed/);
    assert.equal(await store.get('test'), null);
    const data = Buffer.from([0, 255, 42]);
    await store.put('test', data, null);
    const first = await store.get('test');
    assert.deepEqual(first.data, data);
    await assert.rejects(store.put('test', data, null), /precondition/);
    await store.put('test', Buffer.from('next'), first.etag);
    await assert.rejects(store.put('test', data, first.etag), /precondition/);
    assert.equal((await store.get('test')).data.toString(), 'next');

    // Start with the MSI-era signed manifest and no stable setup or selector.
    const previous = signed(release('production', '2.5.4'));
    for (const name of ['manifest.json', 'manifest.json.sig']) {
        await store.put('daemon/' + name, previous[name], null);
    }
    await confirmRemote(target, store, key, served);
    await assert.rejects(confirmRemote(target, store, key, () => data), /Unconfirmed/);
    const builds = [signed(target), signed(target, 'competing')];
    const results = await Promise.allSettled(builds.map(assets =>
        publishCandidate(target, assets, key, revision, store, served)));
    assert.equal(results.filter(result => result.status === 'fulfilled').length, 1);
    const index = results.findIndex(result => result.status === 'fulfilled');
    assert.match(results[1 - index].reason.message, /precondition|Immutable/);
    const assets = builds[index];
    assert.equal(results[index].value, sha256(assets['candidate.json']));
    assert.equal(await store.get(channel), null);
    assert.equal(await store.get('daemon/setup.json'), null);
    assert.deepEqual(await served('daemon/manifest.json'), previous['manifest.json']);
    const gate = { revision, candidateSha256: results[index].value, evidence: evidence(), confirm: 'PROMOTE' };
    assert.equal((await promote(target, gate, key, store, served)).previous, '2.5.4');
    await confirmRemote(target, store, key, served);
    await assert.rejects(promote(target, gate, key, store, served), /precondition/);
    assert.deepEqual(await served('daemon/' + target.installer), assets[target.installer]);
});

test('R2 fails closed for missing preconditions, ambiguous replies and outages', async () => {
    let calls = 0;
    const store = storage({
        get: async path => {
            if (path === 'outage') throw new Error('timeout');
            return {};
        },
        put: async () => { calls++; },
    });
    await assert.rejects(store.get('outage'), /timeout/);
    await assert.rejects(store.get('malformed'), /ETag/);
    for (const etag of [undefined, '', '*', ' ', false]) {
        await assert.rejects(store.put('key', Buffer.alloc(1), etag), /precondition/);
    }
    assert.equal(calls, 0);
    await assert.rejects(store.put('key', Buffer.alloc(1), null), /write failed/);
    assert.equal(calls, 1);
});

test('release diagnostics emit only fixed categories for preview failures', () => {
    const detail = 'private fixture detail';
    for (const [reason, code, expected] of [
        [detail, 10000, 'Preview authentication rejected'],
        [detail, 10063, 'Preview subdomain unavailable'],
        [detail, 10021, 'Preview validation failed'],
        [detail, 10049, 'Preview expired'],
        ['Failed to create a preview token', detail, 'Preview initialization failed'],
        ['Failed to obtain a preview token', detail, 'Preview upload failed'],
        ['Failed to start ProxyWorker or InspectorProxyWorker', detail, 'Local proxy startup failed'],
        [detail, detail, 'Wrangler session unavailable'],
    ]) {
        const error = new Error(detail, { cause: { reason, cause: { code, message: detail } } });
        assert.equal(sessionFailure(error), expected);
    }
    assert.equal(sessionFailure({ cause: { name: 'APIError', code: 10000 } }), 'Preview authentication rejected');
    assert.equal(sessionFailure({ cause: { name: 'APIError', code: detail } }), 'Preview initialization failed');
    assert.equal(sessionFailure(null), 'Wrangler session unavailable');
});

test('pinned Wrangler can initialize a preview when the optional exchange is unavailable', t => {
    // Use a separate process so that Wrangler never sees runner credentials or cached profiles.
    const home = mkdtempSync(join(tmpdir(), 'release-preview-fixture-'));
    t.after(() => rmSync(home, { recursive: true, force: true }));
    execFileSync(process.execPath, ['scripts/daemon-storage/preview-fixture.mjs'], {
        env: {
            PATH: process.env.PATH, HOME: home, TMPDIR: home, CI: 'true',
            MINIFLARE_WORKERD_PATH: process.env.MINIFLARE_WORKERD_PATH,
        },
        timeout: 30000,
    });
});

test('transient remote binding refuses local fallback and disposes without a write', async t => {
    const saved = process.env;
    process.env = { ...saved, GITHUB_ACTIONS: 'true', GITHUB_REPOSITORY: 'joshsymonds/savecraft-client',
        CLOUDFLARE_ACCOUNT_ID: '1'.repeat(32), CLOUDFLARE_API_TOKEN: 'fixture-only' };
    t.after(() => { process.env = saved; });
    let disposed = false;
    let config;
    const connect = async options => {
        assert.equal(options.remoteBindings, true);
        assert.equal(options.persist, false);
        config = options.configPath;
        assert.equal(join(process.env.WRANGLER_CACHE_DIR, '..', 'wrangler.json'), config);
        mkdirSync(process.env.WRANGLER_CACHE_DIR);
        writeFileSync(join(process.env.WRANGLER_CACHE_DIR, 'account'), 'fixture-only');
        const text = readFileSync(config, 'utf8');
        assert.doesNotMatch(text, /fixture-only|1111111111/);
        assert.deepEqual(JSON.parse(text).r2_buckets, [
            { binding: 'INSTALL', bucket_name: target.bucket, remote: true },
        ]);
        return {
            env: { INSTALL: { get: async () => null, put: assert.fail } },
            dispose: async () => { disposed = true; },
        };
    };
    await assert.rejects(withRemote(target, key, assert.fail, assert.fail, connect), /Unconfirmed/);
    assert.ok(disposed);
    assert.throws(() => readFileSync(config), /ENOENT/);
    assert.throws(() => readFileSync(join(process.env.WRANGLER_CACHE_DIR, 'account')), /ENOENT/);
    delete process.env.CLOUDFLARE_API_TOKEN;
    await assert.rejects(withRemote(target, key, assert.fail, assert.fail, assert.fail), /CI credentials/);
});

test('candidate checks every served byte over unauthenticated HTTPS including retries', async () => {
    const store = bucket();
    const assets = signed(target);
    const seen = [];
    let mismatch = true;
    const served = download(target, async (url, options) => {
        assert.equal(url.origin, target.origin);
        assert.equal(options.credentials, 'omit');
        assert.equal(options.headers, undefined);
        assert.equal(options.redirect, 'error');
        const path = url.pathname.slice(1);
        seen.push(path);
        assert.ok(store.objects.has(path));
        return new Response(mismatch && path.endsWith('setup.json') ? 'wrong' : store.objects.get(path));
    });
    const upload = () => publishCandidate(target, assets, key, revision, store, served);
    await assert.rejects(upload(), /Served candidate differs/);
    assert.ok(!store.objects.has(target.prefix + 'candidate.json'));
    mismatch = false;
    seen.length = 0;
    assert.equal(await upload(), sha256(assets['candidate.json']));
    assert.deepEqual(seen, target.files.map(name => target.prefix + name));
    mismatch = true;
    await assert.rejects(upload(), /Served candidate differs/);
    await assert.rejects(download(target, async () => new Response(null, { status: 302 }))('test'), /302/);
});

test('same-version repairs consume fresh evidence and staging needs the full approved revision', async () => {
    const t = release('staging', '0.0.0-dev.10.abcdef0');
    const store = bucket();
    const { apply, gate } = await stage(t, store);
    await assert.rejects(apply({ ...gate, revision: revision.slice(0, 7) + '2'.repeat(33) }), /Inconsistent/);
    await apply(gate);
    store.objects.delete('daemon/setup.json');
    await assert.rejects(apply(gate), /precondition/);
    await assert.rejects(apply({ ...gate, evidence: (Number(gate.evidence.slice(0, 10)) - 1) + gate.evidence.slice(10) }),
        /precondition/);
    assert.equal(store.objects.has('daemon/setup.json'), false);
    await apply();
    assert.ok(store.objects.has('daemon/setup.json'));
});

test('an existing selector rejects a stale replacement and a superseded repair', async () => {
    const store = bucket();
    const baseline = await stage(release('production', '2.8.0'), store);
    await baseline.apply();
    const older = await stage(release('production', '2.9.0'), store);
    const newer = await stage(target, store);
    store.before = async path => {
        if (path !== channel) return;
        delete store.before;
        await newer.apply();
    };
    await assert.rejects(older.apply(), /precondition/);
    assert.equal(JSON.parse(store.objects.get(channel)).version, target.version);
    const next = await stage(release('production', '2.11.0'), store);
    await assert.rejects(newer.apply(newer.gate, async path => {
        const data = store.objects.get(path);
        if (path === 'daemon/manifest.json') await next.apply();
        return data;
    }), /superseded/);
    assert.deepEqual(store.objects.get('daemon/manifest.json'), next.assets['manifest.json']);
});
