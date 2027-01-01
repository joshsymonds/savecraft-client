// Run only in a clean subprocess. All responses are local and no session is opened.
import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { sessionFailure, withRemote } from '../daemon-r2.mjs';

const account = '1'.repeat(32);
const script = '/accounts/' + account + '/workers/scripts/savecraft-daemon-release';
const requests = [];
const server = createServer((req, res) => {
    requests.push(req.method + ' ' + req.url);
    if (req.url === script + '/subdomain/edge-preview') {
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ success: true, result: {
            token: 'fixture', exchange_url: origin + '/exchange',
        } }));
    } else if (req.url === '/exchange') {
        res.writeHead(400, { 'content-type': 'text/html' });
        res.end('Unavailable');
    } else {
        // Stop before starting any remote worker or accessing a bucket.
        res.writeHead(403, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ success: false, errors: [{ code: 10021, message: 'Fixture rejection' }] }));
    }
});
server.listen(0, '127.0.0.1');
await once(server, 'listening');
const origin = 'http://127.0.0.1:' + server.address().port;
try {
    Object.assign(process.env, {
        CLOUDFLARE_API_BASE_URL: origin, CLOUDFLARE_ACCOUNT_ID: account, CLOUDFLARE_API_TOKEN: 'fixture',
        GITHUB_ACTIONS: 'true', GITHUB_REPOSITORY: 'joshsymonds/savecraft-client',
    });
    await assert.rejects(withRemote({ bucket: 'fixture' }, null, assert.fail, assert.fail),
        error => sessionFailure(error) === 'Preview validation failed');
    assert.deepEqual(requests, [
        'GET ' + script + '/subdomain/edge-preview', 'GET /exchange', 'POST ' + script + '/edge-preview',
    ]);
} finally {
    server.close();
}
