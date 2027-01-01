interface Env {
	INSTALL_URL: string;
	SERVER_URL: string;
	REDIRECT_URL: string;
	APP_NAME: string;
	STATUS_PORT: string;
	INSTALL: R2Bucket;
}

interface DaemonManifest {
	version: string;
	ed25519PublicKey?: string;
	platforms: Record<string, unknown>;
}

interface InstallerMetadata {
	version: string;
}

const CLI_PATTERNS = ['curl', 'wget', 'httpie', 'powershell'];

function isCli(userAgent: string): boolean {
	const lower = userAgent.toLowerCase();
	return CLI_PATTERNS.some((p) => lower.includes(p));
}

function isWindows(userAgent: string): boolean {
	const lower = userAgent.toLowerCase();
	return lower.includes('windows') && !lower.includes('windows phone');
}

async function readJson<T>(bucket: R2Bucket, key: string): Promise<T | null> {
	const obj = await bucket.get(key);
	if (!obj) return null;
	return (await obj.json()) as T;
}

async function handleInstallScript(request: Request, env: Env): Promise<Response> {
	const ua = request.headers.get('user-agent') ?? '';

	if (!isCli(ua)) {
		if (isWindows(ua)) {
			return handleWindowsInstall(env);
		}
		return Response.redirect(env.REDIRECT_URL, 302);
	}

	const obj = await env.INSTALL.get('curl/install.sh');
	if (!obj) {
		return new Response('Install script not found\n', { status: 404 });
	}

	// Read metadata from R2 to inject into the script
	const [manifest, metadata] = await Promise.all([
		readJson<DaemonManifest>(env.INSTALL, 'daemon/manifest.json'),
		readJson<InstallerMetadata>(env.INSTALL, 'curl/metadata.json'),
	]);

	const pubkey = manifest?.ed25519PublicKey ?? '';
	const installerVersion = metadata?.version ?? 'dev';

	const script = await obj.text();
	const vars = [
		`SAVECRAFT_INSTALL_URL="${env.INSTALL_URL}"`,
		`SAVECRAFT_SERVER_URL="${env.SERVER_URL}"`,
		`SAVECRAFT_FRONTEND_URL="${env.REDIRECT_URL}"`,
		`SAVECRAFT_INSTALLER_VERSION="${installerVersion}"`,
		`SAVECRAFT_ED25519_PUBKEY="${pubkey}"`,
		`SAVECRAFT_APP_NAME="${env.APP_NAME}"`,
		`SAVECRAFT_STATUS_PORT="${env.STATUS_PORT}"`,
	].join('\n');
	const patched = `${vars}\n${script}`;

	return new Response(patched, {
		headers: {
			'content-type': 'text/x-shellscript; charset=utf-8',
			'content-disposition': 'inline; filename="install.sh"',
			'cache-control': 'no-store',
			'x-content-type-options': 'nosniff',
		},
	});
}

async function handleDaemon(path: string, env: Env): Promise<Response> {
	if (path.includes('..')) {
		return new Response('Bad request\n', { status: 400 });
	}

	// Bookmarks and older clients must never receive a stale standalone MSI.
	if (path.replace(/^v[^/]+\//, "") === `${env.APP_NAME}.msi`) {
		return handleWindowsInstall(env);
	}

	let key = `daemon/${path}`;
	const currentSetup = path === `${env.APP_NAME}-setup.exe`;
	if (currentSetup) {
		// Keep the public URL stable even if a delayed compatibility PUT
		// overwrites the unversioned copy during cutover.
		const release = await readJson<InstallerMetadata>(env.INSTALL, 'daemon/setup.json');
		if (release) key = `daemon/v${release.version}/${path}`;
	}
	const obj = await env.INSTALL.get(key);
	if (!obj) {
		return new Response('Not found\n', { status: 404 });
	}

	const contentType = path.endsWith('.json') ? 'application/json' : 'application/octet-stream';

	return new Response(obj.body, {
		headers: {
			'content-type': contentType,
			'content-length': obj.size.toString(),
			...((currentSetup || path === 'setup.json') && { 'cache-control': 'no-store' }),
			...(path.endsWith(`${env.APP_NAME}-setup.exe`) && {
				'content-disposition': `attachment; filename="${env.APP_NAME}-setup.exe"`,
			}),
		},
	});
}

function handleWindowsInstall(env: Env): Response {
	return Response.redirect(`${env.INSTALL_URL}/daemon/${env.APP_NAME}-setup.exe`, 302);
}

export default {
	async fetch(request: Request, env: Env): Promise<Response> {
		const url = new URL(request.url);
		const path = url.pathname;

		if (path.startsWith('/daemon/')) {
			return handleDaemon(path.slice('/daemon/'.length), env);
		}

		return handleInstallScript(request, env);
	},
} satisfies ExportedHandler<Env>;
