// Offline browser regression: node tests/model-association-browser/run.mjs [evidence-directory]
// Real main.tsx, login, auth guard, model table and dialogs; only server data and
// the unrelated route catalog are isolated. No production server or credentials.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { performance } from 'node:perf_hooks';
import { build } from 'vite';
import tailwindcss from '@tailwindcss/vite';
import { chromium, expect as playwrightExpect } from '@playwright/test';

const expect = playwrightExpect.configure({ timeout: 3000 });
const started = performance.now();
const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const evidenceDir = process.argv[2] && path.resolve(process.argv[2]);
const token = 'synthetic-association-session';
const credentials = { email: 'association-fixture', password: 'synthetic-password' };
const user = {
  id: 'gid://axonhub/User/701', email: credentials.email, firstName: 'Association', lastName: 'Fixture',
  isOwner: false, preferLanguage: 'en', scopes: ['read_channels', 'write_channels', 'read_settings', 'write_settings'],
  roles: [], projects: [],
};
const modelPath = '/admin/models/702/association-settings';
const developerPath = '/admin/system/model-association-settings';
const snapshots = {
  [modelPath]: { settings: {
    disableDeveloperSettingsInheritance: true, loadBalancerStrategy: 'round-robin',
    associations: [{ type: 'regex', priority: 7, regex: { pattern: '^authorized-model-snapshot$' } }],
  } },
  [developerPath]: { settings: { developer_settings: [{ developer: 'fixture-developer', associations: [
    { type: 'channel_tags_model', priority: 3, channelTagsModel: { channelTags: ['authorized-developer-snapshot'], modelId: '' } },
  ] }] } },
};
const model = {
  id: 'gid://axonhub/Model/702', createdAt: '2030-01-01T00:00:00Z', updatedAt: '2030-01-01T00:00:00Z',
  developer: 'fixture-developer', modelID: 'fixture-model', type: 'chat', name: 'Association Fixture Model',
  icon: '', group: 'fixture', modelCard: {}, settings: { associations: [] }, status: 'enabled', associatedChannelCount: 0,
};
const responses = {
  Me: { me: user },
  MyProjects: { myProjects: [] },
  BrandSettings: { brandSettings: { brandName: 'Association Fixture', brandLogo: '', title: 'Association Fixture' } },
  ProviderQuotaStatuses: { queryChannels: { edges: [] } },
  QuotaEnforcementSettings: { quotaEnforcementSettings: { enabled: false, mode: 'EXHAUSTED_ONLY', allowedChannelIDs: [] } },
  SystemGeneralSettings: { systemGeneralSettings: { currencyCode: 'USD', timezone: 'UTC' } },
  GetModels: { models: { edges: [{ node: model, cursor: 'fixture-cursor' }], totalCount: 1,
    pageInfo: { hasNextPage: false, hasPreviousPage: false, startCursor: 'fixture-cursor', endCursor: 'fixture-cursor' } } },
  ProvidersCatalog: { providersCatalog: { data: { providers: { 'fixture-developer': { name: 'Fixture Developer', models: [] } } },
    source: 'builtin', fetchedAt: null, filtered: true } },
  ModelSettings: { systemModelSettings: { fallbackToChannelsOnModelNotFound: false, queryAllChannelModels: false,
    defaultModelAPIIncludeAll: false, autoReasoningEffort: false, modelBlacklistRegex: '', hideUnroutableModelsInList: false, developerSettings: [] } },
  GetAllChannelSummarys: { allChannelSummarys: [] },
  AllChannelTags: { allChannelTags: ['authorized-developer-snapshot'] },
  Models: { queryModels: [{ id: 'fixture-model', status: 'enabled' }] },
  QueryModelChannelConnections: { queryModelChannelConnections: [] },
};

// Keep the actual application entry/error handler without bundling unrelated features.
const routeModule = '\0association-test-routes';
const bundle = await build({
  root, configFile: false, envDir: false, publicDir: false, logLevel: 'error',
  plugins: [{
    name: 'association-test-routes',
    enforce: 'pre',
    resolveId(source, importer) {
      if (source === './routeTree.gen' && importer?.replaceAll('\\', '/').endsWith('/src/main.tsx')) return routeModule;
    },
    load(id) {
      if (id !== routeModule) return;
      return `
        import { createRoute } from '@tanstack/react-router';
        import { Route as root } from '@/routes/__root';
        import { Route as authenticatedImport } from '@/routes/_authenticated/route';
        import { Route as modelsImport } from '@/routes/_authenticated/models/index';
        import { Route as signInImport } from '@/routes/(auth)/sign-in';
        const authenticated = authenticatedImport.update({ id: '/_authenticated', getParentRoute: () => root });
        const models = modelsImport.update({ id: '/models/', path: '/models/', getParentRoute: () => authenticated });
        const signIn = signInImport.update({ id: '/sign-in', path: '/sign-in', getParentRoute: () => root });
        const landing = (path) => createRoute({ path, getParentRoute: () => authenticated, component: () => null });
        export const routeTree = root.addChildren([signIn, authenticated.addChildren([models, landing('/'), landing('/project/playground')])]);
      `;
    },
  }, tailwindcss()],
  resolve: { alias: { '@': path.join(root, 'src') } },
  define: { 'process.env.NODE_ENV': JSON.stringify('production') },
  esbuild: { jsx: 'automatic' }, css: { postcss: {} },
  build: { write: false, target: 'esnext', minify: false, cssMinify: false,
    lib: { entry: path.join(root, 'src/main.tsx'), formats: ['es'], fileName: 'fixture' },
    rollupOptions: { output: { inlineDynamicImports: true } },
  },
});
const outputs = (Array.isArray(bundle) ? bundle : [bundle]).flatMap((item) => item.output);
const script = outputs.find((item) => item.type === 'chunk');
const css = outputs.find((item) => item.type === 'asset' && item.fileName.endsWith('.css'));
assert.ok(script && css);
const html = '<!doctype html><html lang="en"><head><meta charset="UTF-8"><link rel="icon" href="data:,"><link rel="stylesheet" href="/fixture.css"></head><body><div id="root"></div><script type="module" src="/fixture.js"></script></body></html>';
const assets = new Map([
  ['/fixture.js', ['text/javascript', script.code]], ['/fixture.css', ['text/css', css.source]],
  ['/logo.jpg', ['image/jpeg', await readFile(path.join(root, 'public/logo.jpg'))]],
]);
const evidence = { scenarios: [], snapshots: [], operations: [], unexpected: [], pageErrors: [] };
let rejectSnapshot = false;
let origin;
const server = createServer(async (req, res) => {
  const url = new URL(req.url, origin);
  const send = (status, body) => { res.writeHead(status, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }); res.end(JSON.stringify(body)); };
  try {
    assert.equal(req.headers.cookie, undefined, 'fresh synthetic session must not have cookies');
    const asset = assets.get(url.pathname);
    if (asset || ['/', '/models', '/models/', '/sign-in', '/project/playground'].includes(url.pathname)) {
      assert.equal(req.method, 'GET');
      assert.equal(req.headers.authorization, undefined, 'bearer must not leak onto document/assets');
      res.writeHead(200, { 'Content-Type': asset?.[0] ?? 'text/html' });
      res.end(asset?.[1] ?? html);
      return;
    }
    let body = '';
    for await (const chunk of req) body += chunk;
    if (Object.hasOwn(snapshots, url.pathname)) {
      assert.equal(req.method, 'GET');
      assert.equal(url.search, '');
      assert.equal(body, '');
      const authorized = req.headers.authorization === `Bearer ${token}`;
      const status = authorized && !rejectSnapshot ? 200 : 401;
      evidence.snapshots.push({ path: url.pathname, method: req.method, authorized, status, origin });
      send(status, status === 200 ? snapshots[url.pathname] : { error: 'authentication required' });
      return;
    }
    if (url.pathname === '/admin/system/status') {
      assert.equal(req.method, 'GET');
      assert.equal(req.headers.authorization, undefined);
      send(200, { isInitialized: true, capabilities: { monitor: false, managedRecipients: false } });
      return;
    }
    if (url.pathname === '/admin/auth/signin') {
      assert.equal(req.method, 'POST');
      assert.equal(req.headers.authorization, undefined);
      assert.deepEqual(JSON.parse(body), credentials);
      evidence.operations.push('synthetic sign-in');
      send(200, { user, token });
      return;
    }
    assert.equal(url.pathname, '/admin/graphql', `unexpected request ${req.method} ${url.pathname}`);
    assert.equal(req.method, 'POST');
    assert.equal(req.headers.authorization, `Bearer ${token}`);
    const payload = JSON.parse(body);
    const operation = /^\s*query\s+(\w+)/.exec(payload.query)?.[1];
    assert.ok(Object.hasOwn(responses, operation), `unexpected GraphQL operation ${operation ?? payload.query.slice(0, 70)}`);
    evidence.operations.push(operation);
    send(200, { data: responses[operation] });
  } catch (error) {
    evidence.unexpected.push(error.message);
    send(500, { error: error.message });
  }
});
let browser;
let page;
try {
  if (evidenceDir) await mkdir(evidenceDir, { recursive: true });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  origin = `http://127.0.0.1:${server.address().port}`;
  browser = await chromium.launch({ executablePath: process.env.CHROME_PATH,
    headless: true, args: ['--window-position=-32000,-32000', '--no-proxy-server'] });
  const context = await browser.newContext({ locale: 'en-US', viewport: { width: 1440, height: 1000 }, serviceWorkers: 'block' });
  await context.route('**/*', async (route) => {
    if (new URL(route.request().url()).origin === origin) return route.continue();
    evidence.unexpected.push(`outside request blocked: ${route.request().url()}`);
    await route.abort('blockedbyclient');
  });
  await context.routeWebSocket('**/*', (socket) => { evidence.unexpected.push(`WebSocket ${socket.url()}`); socket.close(); });
  page = await context.newPage();
  page.setDefaultTimeout(3000);
  page.on('pageerror', (error) => evidence.pageErrors.push(error.message));
  const session = () => page.evaluate(() => ({
    token: sessionStorage.getItem('axonhub_access_token'), user: sessionStorage.getItem('axonhub_user_info'),
    persistentToken: localStorage.getItem('axonhub_access_token'),
  }));
  async function signIn() {
    await page.getByTestId('sign-in-email').fill(credentials.email);
    await page.getByTestId('sign-in-password').fill(credentials.password);
    await page.getByTestId('sign-in-submit').click();
    await expect(page).toHaveURL(`${origin}/project/playground`);
    await page.getByRole('link', { name: 'Models', exact: true }).click();
    await expect(page.getByTestId('models-table')).toBeVisible();
    await expect(page).toHaveURL(`${origin}/models`);
    assert.equal((await session()).token, token);
  }
  async function openDialog(kind) {
    if (kind === 'model') {
      const row = page.getByRole('row').filter({ hasText: model.name });
      await row.getByTestId('row-actions').click();
      await page.getByRole('menuitem', { name: 'Manage Association', exact: true }).click();
    } else {
      await page.getByRole('button', { name: /^Developer Rules/ }).click();
    }
  }

  // Anonymous page access still returns to the actual sign-in screen and never fetches a snapshot.
  await page.goto(`${origin}/models`);
  await expect(page.getByTestId('sign-in-email')).toBeVisible();
  assert.equal(evidence.snapshots.length, 0);
  assert.equal((await session()).token, null);
  for (const endpoint of [modelPath, developerPath]) {
    const response = await context.request.get(`${origin}${endpoint}`);
    assert.equal(response.status(), 401);
  }
  evidence.scenarios.push('anonymous route guard and unauthenticated snapshot GETs remain denied');

  await signIn();
  const initialSession = await session();
  for (const [kind, endpoint] of [['model', modelPath], ['developer', developerPath]]) {
    const response = page.waitForResponse((response) => response.url() === `${origin}${endpoint}`);
    await openDialog(kind);
    assert.equal((await response).status(), 200);
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByRole('button', { name: 'Add Rule', exact: true })).toBeEnabled();
    await expect(dialog.getByRole('spinbutton')).toHaveValue(kind === 'model' ? '7' : '3');
    if (kind === 'model') {
      await expect(dialog.getByPlaceholder('Enter regex pattern')).toHaveValue('^authorized-model-snapshot$');
      await expect(dialog.getByRole('switch').first()).toBeChecked();
    } else {
      await expect(dialog).toContainText('authorized-developer-snapshot');
    }
    assert.deepEqual(await session(), initialSession, 'opening the editor must retain the active session');
    await expect(page).toHaveURL(`${origin}/models`);
    await expect(page.getByTestId('sign-in-email')).toHaveCount(0);
    if (evidenceDir) await page.screenshot({ path: path.join(evidenceDir, `${kind}-association.png`) });
    evidence.scenarios.push(`${kind} editor opened natively and populated from authorized snapshot`);
    await dialog.getByRole('button', { name: 'Cancel', exact: true }).click();
  }
  assert.deepEqual(evidence.snapshots.filter((item) => item.status === 200).map((item) => [item.path, item.method, item.authorized]),
    [[modelPath, 'GET', true], [developerPath, 'GET', true]]);

  // Genuine server 401s must still reach the real QueryCache handler, not be swallowed.
  rejectSnapshot = true;
  // A document reload starts a fresh QueryClient; do not wait out or bypass its 10s cache.
  await page.reload();
  await expect(page.getByTestId('models-table')).toBeVisible();
  for (const kind of ['model', 'developer']) {
    const endpoint = kind === 'model' ? modelPath : developerPath;
    const response = page.waitForResponse((response) => response.url() === `${origin}${endpoint}`);
    await openDialog(kind);
    assert.equal((await response).status(), 401);
    await expect(page.getByTestId('sign-in-email')).toBeVisible();
    await expect(page).toHaveURL(/\/sign-in(?:\?|$)/);
    assert.deepEqual(await session(), { token: null, user: null, persistentToken: null });
    evidence.scenarios.push(`${kind} snapshot genuine 401 remains visible to session-expiry handling`);
    if (kind === 'model') await signIn();
  }
  assert.deepEqual(evidence.unexpected, []);
  assert.deepEqual(evidence.pageErrors, []);
  evidence.elapsedMs = Math.round(performance.now() - started);
  evidence.passed = true;
  console.log(JSON.stringify(evidence, null, 2));
} catch (error) {
  evidence.passed = false;
  evidence.failure = error.stack;
  evidence.page = page && { url: page.url(), text: await page.locator('body').innerText() };
  if (page && evidenceDir) await page.screenshot({ path: path.join(evidenceDir, 'failure.png') });
  console.error(JSON.stringify(evidence, null, 2));
  throw error;
} finally {
  await browser?.close();
  await new Promise((resolve) => server.close(resolve));
  if (evidenceDir) {
    await mkdir(evidenceDir, { recursive: true });
    await writeFile(path.join(evidenceDir, 'result.json'), JSON.stringify(evidence, null, 2));
  }
}
