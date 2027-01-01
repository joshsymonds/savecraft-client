import assert from 'node:assert/strict';
import { generateKeyPairSync, sign } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { checksums, json, metadata, promote, publicKey, publishCandidate, release, sha256 } from './daemon-assets.mjs';
import { authorize, githubRelease, githubState, prepare, storage } from './daemon-release.mjs';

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
        put(path, data, etag) {
            this.before?.(path);
            assert.equal(etag, this.get(path)?.etag, 'precondition failed');
            objects.set(path, data);
            writes.push(path);
        },
    };
}

function stage(t, store, assets = signed(t)) {
    const hash = publishCandidate(t, assets, key, revision, store);
    const gate = { candidateSha256: hash, evidence: 'test-approval', confirm: 'PROMOTE' };
    const apply = (inputs = gate, source = revision, download = path => store.objects.get(path)) =>
        promote(t, inputs, key, source, store, download);
    return { gate, assets, apply };
}

test('Go manifest and signing commands produce a complete compatible build', t => {
    const dir = mkdtempSync(join(tmpdir(), 'daemon-test-'));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const priv = join(dir, 'test.priv');
    const pub = join(dir, 'test.pub');
    writeFileSync(priv, Buffer.concat([Buffer.from(jwk.d, 'base64url'), raw]));
    writeFileSync(pub, raw);
    for (const [name, bytes] of Object.entries(signed(target))) {
        if (name.startsWith('savecraft-')) writeFileSync(join(dir, name), bytes);
    }
    prepare(target, revision, dir, priv, pub);
    const assets = Object.fromEntries(target.files.map(name => [name, readFileSync(join(dir, name))]));
    const { apply } = stage(target, bucket(), assets);
    assert.deepEqual(apply().assets, assets);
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
    assert.match(manual, /steps.promote.outputs.tag != ''/);
});

test('dispatch requires authorized actor and rerunner, main, confirmation, evidence and digest', () => {
    const valid = {
        GITHUB_EVENT_NAME: 'workflow_dispatch', GITHUB_REF: 'refs/heads/main', GITHUB_ACTOR: 'tester',
        RUN_BY: 'reviewer', DAEMON_PROMOTERS: 'tester, reviewer', EVIDENCE: 'decision_023',
        CANDIDATE_SHA256: 'a'.repeat(64), CONFIRM: 'PROMOTE',
    };
    assert.equal(authorize(valid).evidence, valid.EVIDENCE);
    for (const name of Object.keys(valid)) assert.throws(() => authorize({ ...valid, [name]: '' }));
    for (const change of [
        { GITHUB_EVENT_NAME: 'push' }, { GITHUB_ACTOR: 'test' }, { RUN_BY: 'other' },
        { EVIDENCE: 'bad\ninput' }, { EVIDENCE: 'https://example.test' }, { EVIDENCE: 'a'.repeat(97) },
    ]) assert.throws(() => authorize({ ...valid, ...change }));
});

test('AWS adapter distinguishes missing objects from outages and uses conditional writes', t => {
    const dir = mkdtempSync(join(tmpdir(), 'mock-r2-'));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const calls = [];
    const mock = storage(target, '1'.repeat(32), dir, (...args) => {
        calls.push(args);
        assert.ok(args.includes('savecraft-install'));
        if (args.includes('missing')) throw { stderr: '(NoSuchKey) when calling the GetObject operation' };
        if (args.includes('outage')) throw new Error('timeout');
        if (args.includes('get-object')) writeFileSync(args.at(-1), 'object');
        return '{"ETag":"test"}';
    });
    assert.equal(mock.get('missing'), null);
    assert.throws(() => mock.get('outage'), /timeout/);
    const existing = mock.get('old');
    mock.put('new', existing.data);
    mock.put('old', existing.data, existing.etag);
    assert.deepEqual(calls.at(-2).slice(-2), ['--if-none-match', '*']);
    assert.deepEqual(calls.at(-1).slice(-2), ['--if-match', 'test']);
});

test('partial candidate resumes with identical bytes only, receipt last, zero stable writes', () => {
    const store = bucket();
    store.before = path => { if (path.endsWith('setup.json')) throw new Error('interrupted'); };
    assert.throws(() => stage(target, store), /interrupted/);
    assert.ok(!store.objects.has(target.prefix + 'candidate.json'));
    delete store.before;
    const count = store.writes.length;
    assert.throws(() => stage(target, store, signed(target, 'rebuild')), /Immutable/);
    assert.equal(store.writes.length, count);
    const first = stage(target, store);
    const second = stage(target, store);
    assert.deepEqual(first.gate, second.gate);
    assert.equal(store.writes.at(-1), target.prefix + 'candidate.json');
    assert.deepEqual(store.writes, target.files.map(name => target.prefix + name));
    assert.throws(() => stage(target, store, signed(target, 'other')), /Immutable/);
});

test('reject a conflicting legacy object before filling any holes', () => {
    const store = bucket();
    store.objects.set(target.prefix + 'manifest.json', Buffer.from('different'));
    assert.throws(() => stage(target, store), /Immutable/);
    assert.equal(store.writes.length, 0);
});

test('reject every missing or changed file, wrong approval, revision or served bytes before promotion', () => {
    const store = bucket();
    const { apply, gate, assets } = stage(target, store);
    const count = store.writes.length;
    for (const name of target.files) {
        const path = target.prefix + name;
        store.objects.delete(path);
        assert.throws(() => apply());
        store.objects.set(path, Buffer.from('altered'));
        assert.throws(() => apply());
        store.objects.set(path, assets[name]);
    }
    assert.throws(() => apply({ ...gate, candidateSha256: 'f'.repeat(64) }), /differs/);
    assert.throws(() => apply(gate, '2'.repeat(40)), /Inconsistent/);
    assert.throws(() => apply(gate, revision, () => Buffer.from('wrong')), /inconsistent/);
    assert.equal(store.writes.length, count);
});

test('reject signed manifest with a different origin, version or platform', () => {
    for (const change of [
        m => { m.platforms['linux-amd64'].url = 'https://example.test/binary'; },
        m => { m.version = '2.9.0'; },
        m => { delete m.tray['windows-amd64']; },
    ]) {
        const assets = signed(target);
        const m = JSON.parse(assets['manifest.json']);
        change(m);
        assets['manifest.json'] = json(m);
        assert.throws(() => stage(target, bucket(), reseal(target, assets)), /Manifest/);
    }
});

test('legacy setup and signed manifest are independent floors, including pre-setup installs', () => {
    for (const name of ['setup.json', 'manifest.json']) {
        const store = bucket();
        const { apply } = stage(target, store);
        const newer = signed(release('production', '2.11.0'));
        store.objects.set('daemon/' + name, newer[name]);
        if (name === 'manifest.json') store.objects.set('daemon/' + name + '.sig', newer[name + '.sig']);
        assert.throws(() => apply(), /stable/);
        store.objects.set('daemon/' + name, Buffer.from('{}'));
        assert.throws(() => apply());
        assert.ok(!store.objects.has(channel));
    }
});

test('interruption at any promotion write resumes without changing candidate or announcing a rollback', () => {
    const old = signed(release('production', '2.9.9'));
    for (const interrupted of [channel, ...target.files.filter(f => !f.startsWith('candidate')).map(f => 'daemon/' + f)]) {
        const store = bucket();
        for (const f of ['manifest.json', 'manifest.json.sig', 'setup.json']) store.objects.set('daemon/' + f, old[f]);
        const { assets, apply } = stage(target, store);
        store.before = path => { if (path === interrupted) throw new Error('interrupted'); };
        assert.throws(() => apply(), /interrupted/);
        delete store.before;
        assert.equal(apply().previous, '2.9.9');
        assert.equal(JSON.parse(store.objects.get(channel)).version, target.version);
        for (const f of target.files) {
            assert.deepEqual(store.objects.get(target.prefix + f), assets[f]);
            if (!f.startsWith('candidate')) assert.deepEqual(store.objects.get('daemon/' + f), assets[f]);
        }
        const count = store.writes.length;
        assert.deepEqual(apply().assets, assets);
        assert.equal(store.writes.length, count);
    }
});

test('promotion rejects stale and conflicting races, including equal staging runs', () => {
    for (const [old, next] of [
        [release('production', '2.9.9'), target],
        [release('staging', '0.0.0-dev.9.abcdef0'), release('staging', '0.0.0-dev.10.abcdef0')],
    ]) {
        const store = bucket();
        const a = stage(old, store);
        const b = stage(next, store);
        store.before = path => {
            if (path !== channel) return;
            delete store.before;
            b.apply();
        };
        assert.throws(() => a.apply(), /precondition/);
        assert.throws(() => a.apply(), /newer/);
        store.objects.set(channel, json({version: next.version, candidateSha256: '0'.repeat(64)}));
        assert.throws(() => b.apply(), /conflict/);
    }
    assert.throws(() => release('production', '0.0.0-dev.10.abcdef0'));
    assert.throws(() => release('production', '1.2.03'));
    assert.throws(() => release('staging', '2.6.0'));
    assert.throws(() => release('staging', '0.0.0-dev.1.abcdef0').compare('0.0.0-dev.1.abcdef1'));
});

test('production cannot regress past a previous independent GitHub release', () => {
    assert.throws(() => githubState(target, () => 'daemon-v2.11.0\tfalse'), /Newer/);
    assert.equal(githubState(target, () => 'daemon-v2.9.0\tfalse\ndaemon-v2.11.0\ttrue'), 'absent');
    const store = bucket();
    const { gate } = stage(target, store);
    assert.throws(() => promote(target, gate, key, revision, store, path => store.objects.get(path), true), /published/);
    assert.ok(!store.objects.has(channel));
});

test('failed draft upload is retried, mismatches block publication, published retries stay quiet', () => {
    const assets = signed(target);
    let draft = false;
    let exists = false;
    let broken = true;
    const gh = (program, action, sub, ...args) => {
        assert.equal(program, 'gh');
        if (action === 'api') return exists ? 'daemon-v2.10.0\t' + draft : '';
        assert.equal(action, 'release');
        if (sub === 'create') {
            assert.ok(args.includes('--draft') && args.includes('--verify-tag') && args.includes('daemon-v2.9.9'));
            assert.ok(!exists);
            draft = exists = true;
        } else if (sub === 'view') {
            return JSON.stringify({isDraft: draft});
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
    const publish = () => githubRelease('daemon-v2.10.0', '2.9.9', assets, githubState(target, gh), gh);
    assert.throws(publish, /interrupted/);
    broken = false;
    assert.equal(publish(), true);
    assert.equal(publish(), false);
    broken = true;
    assert.throws(publish, /differ/);
});

test('previous Worker follows setup.json even before its setup alias can be verified', () => {
    const store = bucket();
    const previous = release('production', '2.9.0');
    const old = signed(previous);
    store.objects.set('daemon/setup.json', old['setup.json']);
    store.objects.set(previous.prefix + previous.installer, old[previous.installer]);
    const { apply, gate, assets } = stage(target, store);
    const legacyWorker = path => {
        if (path !== 'daemon/' + target.installer) return store.objects.get(path);
        const pointer = JSON.parse(store.objects.get('daemon/setup.json'));
        return store.objects.get('daemon/v' + pointer.version + '/' + target.installer);
    };
    assert.deepEqual(legacyWorker('daemon/' + target.installer), old[target.installer]);
    apply(gate, revision, legacyWorker);
    assert.deepEqual(legacyWorker('daemon/' + target.installer), assets[target.installer]);
});

test('forward promotion uses a conditional replace and leaves old versioned setup available', () => {
    const store = bucket();
    const previous = release('production', '2.9.0');
    const old = stage(previous, store);
    old.apply();
    const next = stage(target, store);
    assert.deepEqual(store.objects.get('daemon/setup.json'), old.assets['setup.json']);
    assert.deepEqual(store.objects.get('daemon/manifest.json'), old.assets['manifest.json']);
    assert.equal(next.apply().previous, previous.version);
    assert.throws(() => old.apply(), /newer/);
    for (const f of previous.files) assert.deepEqual(store.objects.get(previous.prefix + f), old.assets[f]);
});
