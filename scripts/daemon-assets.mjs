// The build and promotion workflows share this verifier. Promotion has no signing key.
import { createHash, createPublicKey, verify } from 'node:crypto';
import { isDeepStrictEqual } from 'node:util';

const digest = /^[0-9a-f]{64}$/;
const receipt = 'candidate.json';
const sums = 'checksums-sha256.txt';
const manifest = 'manifest.json';
const setup = 'setup.json';
const channel = 'channels/daemon.json';

export const sha256 = data => createHash('sha256').update(data).digest('hex');
export const json = data => Buffer.from(JSON.stringify(data) + '\n');

function requireValue(condition, message) {
    if (!condition) throw new Error(message);
}

function order(environment, version) {
    requireValue(typeof version === 'string', 'Missing version');
    if (environment === 'staging') {
        const match = /^0\.0\.0-dev\.([1-9]\d{0,8})\.[0-9a-f]{7}$/.exec(version);
        requireValue(match, 'Invalid staging version');
        return [Number(match[1])];
    }
    requireValue(environment === 'production' && /^(0|[1-9]\d{0,4})(\.(0|[1-9]\d{0,4})){2}$/.test(version),
        'Invalid production version or environment');
    return version.split('.').map(Number);
}

export function release(environment, version) {
    const rank = order(environment, version);
    const prod = environment === 'production';
    const app = prod ? 'savecraft' : 'savecraft-staging';
    const origin = prod ? 'https://install.savecraft.gg' : 'https://staging-install.savecraft.gg';
    const bucket = prod ? 'savecraft-install' : 'savecraft-install-staging';
    const prefix = 'daemon/v' + version + '/';
    const installer = app + '-setup.exe';
    const components = [
        'daemon-linux-amd64', 'daemon-linux-arm64', 'daemon-darwin-amd64',
        'daemon-darwin-arm64', 'daemon-windows-amd64.exe', 'tray-windows-amd64.exe',
    ].map(name => app + '-' + name);
    const binaries = [...components, installer];
    // Reserve a version with the deterministic signature over the entire inventory.
    // Write the receipt last so incomplete candidates cannot pass the operator gate.
    const files = [receipt + '.sig', sums, installer, setup,
        ...components.flatMap(name => [name, name + '.sig']), manifest + '.sig', manifest, receipt];
    function compare(current) {
        const other = order(environment, current);
        for (const [i, part] of rank.entries()) {
            if (part !== other[i]) return part - other[i];
        }
        requireValue(version === current, 'Conflicting staging builds for the same run');
        return 0;
    }
    return { environment, version, app, origin, bucket, prefix, installer, components, binaries, files, compare };
}

export function checksums(target, assets) {
    return Buffer.from(target.binaries.map(name => sha256(assets[name]) + '  ' + name + '\n').join(''));
}

export function metadata(target, assets, revision) {
    const setupBytes = json({ version: target.version, sha256: sha256(assets[target.installer]) });
    const candidate = json({
        version: target.version, revision, manifestSha256: sha256(assets[manifest]),
        setupSha256: sha256(setupBytes), checksumsSha256: sha256(assets[sums]),
    });
    return { [setup]: setupBytes, [receipt]: candidate };
}

function signature(key, data, sig, name) {
    requireValue(sig?.length === 64 && verify(null, data, key, sig), 'Invalid signature for ' + name);
}

export function publicKey(raw) {
    requireValue(raw.length === 32, 'Invalid release key');
    return createPublicKey({ key: { kty: 'OKP', crv: 'Ed25519', x: raw.toString('base64url') }, format: 'jwk' });
}

export function verifyAssets(target, assets, key, revision) {
    for (const name of target.files) requireValue(assets[name]?.length, 'Missing or empty ' + name);
    for (const name of [receipt, manifest, ...target.components]) {
        signature(key, assets[name], assets[name + '.sig'], name);
    }
    requireValue(/^[a-f0-9]{40}$/.test(revision), 'Invalid source commit');
    if (target.environment === 'staging') {
        requireValue(target.version.endsWith('.' + revision.slice(0, 7)), 'Wrong staging commit');
    }
    const expected = metadata(target, assets, revision);
    for (const name of [setup, receipt]) {
        requireValue(expected[name].equals(assets[name]), 'Inconsistent ' + name);
    }
    requireValue(checksums(target, assets).equals(assets[sums]), 'Incorrect checksums');
    const expectedManifest = {
        version: target.version,
        ed25519PublicKey: key.export({ type: 'spki', format: 'der' }).toString('base64'),
        platforms: {}, tray: {},
    };
    for (const name of target.components) {
        const [kind, os, arch] = name.slice(target.app.length + 1).replace(/\.exe$/, '').split('-');
        const url = target.origin + '/' + target.prefix + name;
        const entries = kind === 'tray' ? expectedManifest.tray : expectedManifest.platforms;
        entries[os + '-' + arch] = { url, signatureUrl: url + '.sig', sha256: sha256(assets[name]) };
    }
    requireValue(isDeepStrictEqual(JSON.parse(assets[manifest]), expectedManifest), 'Manifest does not match build');
    return sha256(assets[receipt]);
}

// Storage returns null only for NoSuchKey. All writes are conditional, including
// retries. Never retry a failed precondition with an unconditional PUT.
async function write(store, key, data, previous) {
    if (previous?.data.equals(data)) return;
    await store.put(key, data, previous === null ? null : previous.etag);
    requireValue((await store.get(key))?.data.equals(data), 'Readback failed for ' + key);
}

// getPlatformProxy does not expose a remote-session flag. With persistence
// disabled, a local fallback is empty. Require existing signed channel bytes
// from both R2 and the public origin before allowing even a reservation.
export async function confirmRemote(target, store, key, download, report = () => {}) {
    const pointer = await store.get(channel);
    report('R2 selector lookup completed');
    // An interrupted promotion may have partially copied the legacy pair.
    const prefix = pointer ? release(target.environment, JSON.parse(pointer.data).version).prefix : 'daemon/';
    const path = prefix + manifest;
    const data = (await store.get(path))?.data;
    const sig = (await store.get(path + '.sig'))?.data;
    requireValue(data && sig, 'Unconfirmed remote R2 binding');
    report('R2 manifest pair present. Comparing with public HTTPS');
    requireValue(data.equals(await download(path)) && sig.equals(await download(path + '.sig')),
        'Unconfirmed remote R2 binding');
    report('Public bytes match. Checking the signature and channel identity');
    signature(key, data, sig, path);
    const value = JSON.parse(data);
    const current = release(target.environment, value.version);
    requireValue((!pointer || prefix === current.prefix) &&
        value.platforms?.['linux-amd64']?.url === target.origin + '/' + current.prefix + target.app + '-daemon-linux-amd64',
        'Wrong remote R2 channel');
}

async function stable(target, store, key) {
    const pointer = await store.get(channel);
    const current = pointer && JSON.parse(pointer.data);
    if (pointer) {
        requireValue(typeof current.candidateSha256 === 'string' && digest.test(current.candidateSha256), 'Invalid stable digest');
        requireValue(target.compare(current.version) >= 0, 'A newer version is already stable');
    }
    // Include both pre-cutover floors, even if a previous upload stopped
    // between them. Once switched, a partially copied legacy pair is repairable.
    const floors = {};
    for (const name of [manifest, setup]) {
        const obj = await store.get('daemon/' + name);
        if (!obj) continue;
        const value = JSON.parse(obj.data);
        if (name === setup) requireValue(typeof value.sha256 === 'string' && digest.test(value.sha256), 'Invalid setup digest');
        if (name === manifest && !pointer) {
            signature(key, obj.data, (await store.get('daemon/' + name + '.sig'))?.data, name);
        }
        const delta = target.compare(value.version);
        requireValue(delta > 0 || (delta === 0 && current?.version === target.version),
            'Cannot replace a stable version');
        floors[name] = value.version;
    }
    return { pointer, current, previous: current?.version ?? floors[manifest] ?? floors[setup] ?? null };
}

export async function publishCandidate(target, assets, key, revision, store, download) {
    const hash = verifyAssets(target, assets, key, revision);
    const { current } = await stable(target, store, key);
    if (current?.version === target.version) {
        requireValue(current.candidateSha256 === hash, 'Stable candidate conflict');
    }
    // Check the whole namespace before filling any holes, including versions
    // written by the previous pipeline with no signed receipt.
    const existing = {};
    for (const name of target.files) {
        const obj = await store.get(target.prefix + name);
        requireValue(!obj || obj.data.equals(assets[name]), 'Immutable candidate conflict for ' + name);
        existing[name] = obj;
    }
    for (const name of target.files) {
        const path = target.prefix + name;
        await write(store, path, assets[name], existing[name]);
        requireValue(assets[name].equals(await download(path)), 'Served candidate differs for ' + name);
    }
    return hash;
}

export function checkGate({ candidateSha256, revision, evidence, confirm }, now = Date.now()) {
    const match = /^(\d{10})-([a-zA-Z0-9][a-zA-Z0-9._-]{5,79})$/.exec(evidence ?? '');
    const age = now - Number(match?.[1]) * 1000;
    requireValue(confirm === 'PROMOTE' && digest.test(candidateSha256) && /^[0-9a-f]{40}$/.test(revision) &&
        age >= 0 && age <= 15 * 60 * 1000, 'Missing, expired or invalid approval');
    return match[2];
}

export async function promote(target, gate, key, store, download, published = false) {
    checkGate(gate);
    const assets = {};
    for (const name of target.files) {
        const path = target.prefix + name;
        const obj = await store.get(path);
        requireValue(obj && obj.data.equals(await download(path)), 'Missing or inconsistent candidate ' + name);
        assets[name] = obj.data;
    }
    const hash = verifyAssets(target, assets, key, gate.revision);
    requireValue(hash === gate.candidateSha256, 'Candidate differs from approval');
    const { pointer, current, previous } = await stable(target, store, key);
    const retry = current?.version === target.version;
    if (retry) {
        requireValue(current.candidateSha256 === hash, 'Stable candidate conflict');
    } else {
        requireValue(!published, 'Cannot replace a published version');
    }

    // Consume the opaque approval ID once per bucket, even on repair runs.
    // A refreshed timestamp alone cannot authorize replay of the same ID.
    const approval = 'channels/approvals/' + sha256(checkGate(gate));
    await write(store, approval, json({ version: target.version, revision: gate.revision, candidateSha256: hash }), null);
    checkGate(gate);
    if (!retry) {
        await write(store, channel, json({ version: target.version, candidateSha256: hash, previous }), pointer);
    }

    // The MSI-era Worker serves raw objects. Copy setup before advertising it.
    // Intermediate Workers follow setup.json, so verify setup after both writes.
    async function requireActive() {
        const active = JSON.parse((await store.get(channel)).data);
        requireValue(active.version === target.version && active.candidateSha256 === hash, 'Promotion superseded');
    }
    const aliases = [target.installer, setup, sums, ...target.components.flatMap(name => [name, name + '.sig']),
        manifest + '.sig', manifest];
    for (const name of aliases) {
        const path = 'daemon/' + name;
        const obj = await store.get(path);
        await requireActive();
        await write(store, path, assets[name], obj);
        if (name === target.installer) continue;
        if (name === setup) {
            requireValue(assets[target.installer].equals(await download('daemon/' + target.installer)),
                'Stable setup differs');
        }
        requireValue(assets[name].equals(await download(path)), 'Stable download differs for ' + name);
    }
    await requireActive();
    return { assets, previous: retry ? current.previous : previous };
}
