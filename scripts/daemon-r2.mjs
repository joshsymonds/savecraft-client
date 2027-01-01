// The only remote binding in the release pipeline. Never enable it in dev.
import { mkdtempSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { confirmRemote } from './daemon-assets.mjs';

export function storage(bucket) {
    if (!bucket?.get || !bucket.put) throw new Error('Missing R2 binding');
    return {
        async get(key) {
            const object = await bucket.get(key);
            if (object === null) return null;
            if (!validETag(object?.etag)) throw new Error('Missing R2 ETag for ' + key);
            return { etag: object.etag, data: Buffer.from(await object.arrayBuffer()) };
        },
        async put(key, data, etag) {
            // Only an explicit null means we observed absence.
            if (etag !== null && !validETag(etag)) throw new Error('Missing R2 precondition for ' + key);
            const onlyIf = etag === null ? { etagDoesNotMatch: '*' } : { etagMatches: etag };
            // Wrangler's proxy serializes ArrayBuffers, not Node Buffer views.
            const result = await bucket.put(key, new Uint8Array(data).buffer, { onlyIf });
            if (!validETag(result?.etag)) throw new Error('R2 precondition or write failed for ' + key);
        },
    };
}

function validETag(value) {
    return typeof value === 'string' && /^[a-zA-Z0-9-]+$/.test(value);
}

export function wranglerProxy(options) {
    const require = createRequire(import.meta.url);
    const { getPlatformProxy } = require('./daemon-storage/node_modules/wrangler');
    return getPlatformProxy(options);
}

// Only fixed labels may reach CI. SDK exceptions can contain request data.
export function sessionFailure(error) {
    const event = error?.cause;
    switch (event?.cause?.code ?? event?.code) {
    case 10000: return 'Preview authentication rejected';
    case 10063: return 'Preview subdomain unavailable';
    case 10021: return 'Preview validation failed';
    case 10049: return 'Preview expired';
    }
    if (event?.name === 'APIError') return 'Preview initialization failed';
    switch (event?.reason) {
    case 'Failed to create a preview token': return 'Preview initialization failed';
    case 'Failed to obtain a preview token': return 'Preview upload failed';
    case 'Failed to start ProxyWorker or InspectorProxyWorker': return 'Local proxy startup failed';
    }
    return 'Wrangler session unavailable';
}

export async function withRemote(target, key, download, run, connect = wranglerProxy) {
    const env = process.env;
    if (env.GITHUB_ACTIONS !== 'true' || env.GITHUB_REPOSITORY !== 'joshsymonds/savecraft-client' ||
        !/^[0-9a-f]{32}$/.test(env.CLOUDFLARE_ACCOUNT_ID) || !env.CLOUDFLARE_API_TOKEN?.trim()) {
        throw new Error('Remote R2 requires release CI credentials');
    }
    const dir = mkdtempSync(join(tmpdir(), 'daemon-r2-'));
    try {
        const configPath = join(dir, 'wrangler.json');
        writeFileSync(configPath, JSON.stringify({
            name: 'savecraft-daemon-release',
            compatibility_date: '2025-04-28',
            r2_buckets: [{ binding: 'INSTALL', bucket_name: target.bucket, remote: true }],
        }));
        // Wrangler writes a debug file even at log level "none". Both jobs run on Linux.
        const log = join(dir, 'wrangler.log');
        symlinkSync('/dev/null', log);
        Object.assign(env, {
            WRANGLER_CACHE_DIR: join(dir, 'cache'),
            WRANGLER_LOG: 'none', WRANGLER_LOG_PATH: log, WRANGLER_LOG_SANITIZE: 'true',
            WRANGLER_SEND_METRICS: 'false', CLOUDFLARE_CF_FETCH_ENABLED: 'false',
        });
        console.log('Opening ephemeral Wrangler R2 session and verifying the existing signed channel');
        let proxy;
        try {
            proxy = await connect({ configPath, persist: false, remoteBindings: true, envFiles: [] });
        } catch (error) {
            console.error(sessionFailure(error));
            throw error;
        }
        try {
            const store = storage(proxy.env.INSTALL);
            console.log('Wrangler connected. Reading the signed channel from R2');
            await confirmRemote(target, store, key, download, phase => console.log(phase));
            console.log('Existing R2 manifest and signature match public HTTPS');
            return await run(store);
        } finally {
            await proxy.dispose();
        }
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
}
