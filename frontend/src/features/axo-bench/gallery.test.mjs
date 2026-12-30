import { createServer } from 'vite';
import { Children, act, createElement as h, isValidElement } from 'react';
import { createRoot } from 'react-dom/client';
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Navigate, RouterContextProvider } from '@tanstack/react-router';
import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider } from 'react-i18next';

const document = new EventTarget();
const window = Object.assign(new EventTarget(), {
  document,
  HTMLIFrameElement: class {},
  location: { hostname: 'localhost', origin: 'http://localhost:5173' },
});
document.defaultView = window;
const storageData = new Map();
const storage = {
  getItem: (key) => (storageData.has(key) ? storageData.get(key) : null),
  setItem: (key, value) => storageData.set(key, String(value)),
  removeItem: (key) => storageData.delete(key),
  clear: () => storageData.clear(),
};
const originals = Object.getOwnPropertyDescriptors(globalThis);
const install = (key, value) => Object.defineProperty(globalThis, key, { configurable: true, value });
const restore = (key) => (originals[key] ? Object.defineProperty(globalThis, key, originals[key]) : delete globalThis[key]);

let vite,
  galleryResults,
  galleryPage,
  initialGallery,
  buildStatusTargets,
  computeNativeMonitorRate,
  filterStatusTargets,
  benchChannelCanRun,
  benchModels,
  benchPollInterval,
  groupNameOverride,
  keepaliveGroupName,
  isValidScheduleInterval,
  Gallery,
  Artifact,
  Score,
  progressCounts,
  BenchRoute,
  BenchWorksRoute,
  BenchPage,
  BenchWorksPage,
  BenchControls,
  useAvailableSidebarData,
  useAuthStore,
  projects,
  i18n,
  rq;

function findNode(node, predicate) {
  if (!isValidElement(node)) return;
  if (predicate(node)) return node;
  for (const child of Children.toArray(node.props?.children)) {
    const found = findNode(child, predicate);
    if (found) return found;
  }
}

before(async () => {
  // React Query chooses whether to schedule intervals when its module loads.
  install('window', window);
  try {
    rq = await import('@tanstack/react-query');
  } finally {
    restore('window');
  }
  install('localStorage', storage);
  vite = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    appType: 'custom',
  });
  ({ galleryResults, galleryPage, initialGallery } = await vite.ssrLoadModule('/src/features/axo-bench/gallery.ts'));
  ({ buildStatusTargets, computeNativeMonitorRate, filterStatusTargets } = await vite.ssrLoadModule('/src/features/axo-bench/status.ts'));
  ({ benchChannelCanRun, benchModels, benchPollInterval, isValidScheduleInterval, progressCounts, keepaliveGroupName, groupNameOverride } =
    await vite.ssrLoadModule('/src/features/axo-bench/data.ts'));
  ({ Gallery } = await vite.ssrLoadModule('/src/features/axo-bench/gallery-view.tsx'));
  ({ Artifact } = await vite.ssrLoadModule('/src/features/axo-bench/artifact.tsx'));
  ({ Score } = await vite.ssrLoadModule('/src/features/axo-bench/shared.tsx'));
  ({ BenchControls } = await vite.ssrLoadModule('/src/features/axo-bench/controls.tsx'));
  ({ default: BenchPage } = await vite.ssrLoadModule('/src/features/axo-bench/index.tsx'));
  ({ default: BenchWorksPage } = await vite.ssrLoadModule('/src/features/axo-bench/works-page.tsx'));
  ({ Route: BenchRoute } = await vite.ssrLoadModule('/src/routes/_authenticated/bench/index.tsx'));
  ({ Route: BenchWorksRoute } = await vite.ssrLoadModule('/src/routes/_authenticated/bench-works/index.tsx'));
  ({ useAvailableSidebarData } = await vite.ssrLoadModule('/src/sidebar.ts'));
  ({ useAuthStore } = await vite.ssrLoadModule('/src/stores/authStore.ts'));
  ({ useProjectStore: projects } = await vite.ssrLoadModule('/src/stores/projectStore.ts'));
  ({ default: i18n } = await vite.ssrLoadModule('/src/lib/i18n.ts'));
  await i18n.changeLanguage('en');
  install('window', window);
  install('IS_REACT_ACT_ENVIRONMENT', true);
  rq.notifyManager.setScheduler(queueMicrotask);
});

after(async () => {
  rq?.notifyManager.setScheduler(rq.defaultScheduler);
  for (const key of ['window', 'localStorage', 'IS_REACT_ACT_ENVIRONMENT']) restore(key);
  await vite?.close();
});

function run(id, number, overrides = {}) {
  return Object.freeze({
    id,
    channel_id: 'alpha',
    channel: 'Alpha',
    model: 'Model-X',
    cli: 'codex',
    status: 'completed',
    created_at: new Date(Date.UTC(2026, 0, number)).toISOString(),
    requests: 1,
    artifact: true,
    ...overrides,
  });
}

function schedule(id, overrides = {}) {
  return Object.freeze({
    id,
    channel_id: 'alpha',
    channel: 'Alpha',
    model: 'Model-X',
    cli: 'codex',
    interval_minutes: 60,
    next_at: new Date(Date.UTC(2026, 0, 20, 12, 0)).toISOString(),
    ...overrides,
  });
}

function makeRouter(initialPath = '/bench') {
  const rootRoute = createRootRoute();
  const authRoute = createRoute({ getParentRoute: () => rootRoute, id: '/_authenticated' });
  return createRouter({
    history: createMemoryHistory({ initialEntries: [initialPath] }),
    routeTree: rootRoute.addChildren([
      authRoute.addChildren([
        createRoute({ getParentRoute: () => authRoute, path: 'bench', validateSearch: BenchRoute.options.validateSearch }),
        createRoute({
          getParentRoute: () => authRoute,
          path: 'bench-works',
          validateSearch: BenchWorksRoute.options.validateSearch,
        }),
      ]),
    ]),
  });
}

const runs = Object.freeze([
  run('first', 1, { model: 'Legacy', question: '01-landing.txt' }),
  run('empty', 7, { channel_id: 'other', channel: 'Other', artifact: false }),
  run('failed', 6, { status: 'failed', artifact: false, error: 'CLI timeout' }),
  run('partial', 3, { channel_id: 'same-name', status: 'failed', artifact: true }),
  run('pending', 5, { channel_id: 'new', channel: 'New', status: 'running', artifact: false }),
  run('latest-work', 4),
  run('stopped', 2, { channel_id: 'other', channel: 'Other', artifact: false, status: 'stopped' }),
]);

test('identical visible names distinguish default models and colliding account IDs', async () => {
  const { benchChannelOptions } = await vite.ssrLoadModule('/src/features/axo-bench/data.ts');
  const options = benchChannelOptions([
    { id: 'glm', name: 'Alpha  2 ', defaultTestModel: 'glm-5', supportedModels: ['other', 'glm-5'] },
    { id: 'ds', name: 'Alpha 2', defaultTestModel: '', supportedModels: ['deepseek'] },
    { id: 'solo', name: 'Beta', defaultTestModel: 'model', supportedModels: [] },
  ]);
  assert.deepEqual(options, [
    { value: 'glm', label: 'Alpha 2 · glm-5' },
    { value: 'ds', label: 'Alpha 2 · deepseek' },
    { value: 'solo', label: 'Beta' },
  ]);

  const sameModelAccounts = benchChannelOptions([
    { id: 'acct-1', name: 'Shared', defaultTestModel: 'gpt-5', supportedModels: ['gpt-5'] },
    { id: 'acct-2', name: 'Shared ', defaultTestModel: 'gpt-5', supportedModels: ['gpt-5'] },
  ]);
  assert.deepEqual(sameModelAccounts, [
    { value: 'acct-1', label: 'Shared · gpt-5 · acct-1' },
    { value: 'acct-2', label: 'Shared · gpt-5 · acct-2' },
  ]);
});

test('stale model defaults never revive retired targets; monitoring stays independent of route switches', async () => {
  const target = { status: 'disabled', defaultTestModel: 'gpt-6.1-sol', supportedModels: ['gpt-6.3-astra', '', 'gpt-6.3-astra'] };
  assert.deepEqual(benchModels(target), ['gpt-6.3-astra']);
  assert.equal(benchChannelCanRun(target, 'gpt-6.3-astra'), true);
  assert.equal(benchChannelCanRun({ ...target, status: 'archived' }, 'gpt-6.3-astra'), false);
  assert.equal(benchChannelCanRun(undefined, 'gpt-6.3-astra'), false);
});

test('gallery groups by (channel_id, model), preserves distinct same-label accounts, and keeps newerAttempt', () => {
  const { rows, counts, duplicateLabels } = galleryResults(runs, '', 'groups');
  // alpha has two distinct models (Model-X and Legacy); same-name has identical visible label 'Alpha' & Model-X
  assert.deepEqual(
    rows.map(({ run, attempts }) => [run.id, run.channel_id, run.model, attempts]),
    [
      ['latest-work', 'alpha', 'Model-X', 2],
      ['partial', 'same-name', 'Model-X', 1],
      ['first', 'alpha', 'Legacy', 1],
      ['empty', 'other', 'Model-X', 2],
      ['pending', 'new', 'Model-X', 1],
    ]
  );
  assert.equal(rows[0].newerAttempt.error, 'CLI timeout');
  assert.equal(duplicateLabels.has('Alpha'), true);
  assert.equal(duplicateLabels.has('Other'), false);
  assert.deepEqual(counts, { groups: 5, works: 3, failed: 2, missing: 3, running: 1 });
  const ids = (filter) => galleryResults(runs, '', filter).rows.map(({ run }) => run.id);
  assert.deepEqual(ids('works'), ['latest-work', 'partial', 'first']);
  assert.deepEqual(ids('failed'), ['failed', 'partial']);
  assert.deepEqual(ids('missing'), ['empty', 'failed', 'stopped']);
  assert.deepEqual(ids('running'), ['pending']);
});

test('search reaches questions and account IDs; group history restores exact (channel_id, model) attempts only', () => {
  const query = '  01-LANDING   alPH  ';
  const { rows, counts } = galleryResults(runs, query, 'groups');
  assert.deepEqual(
    rows.map(({ run, attempts }) => [run.id, attempts]),
    [['first', 1]]
  );
  assert.equal(counts.failed, 0);
  // Drilling into (alpha, Model-X) must not include alpha/Legacy or same-name/Model-X.
  assert.deepEqual(
    galleryResults(runs, query, 'groups', { channelId: 'alpha', model: 'Model-X' }).rows.map(({ run }) => run.id),
    ['failed', 'latest-work']
  );
  assert.deepEqual(
    galleryResults(runs, 'same-name', 'groups').rows.map(({ run }) => run.id),
    ['partial']
  );
  assert.deepEqual(galleryResults(runs, 'unknown', 'works').rows, []);
});

test('empty, single and shrinking result sets cannot strand the reader beyond the last page', () => {
  const results = (input) => galleryResults(input, '', 'groups').rows;
  assert.deepEqual(galleryPage(results([]), 2).items, []);
  assert.equal(galleryPage(results([runs[0]]), 2).items[0].run.id, 'first');
  const many = results(Array.from({ length: 41 }, (_, n) => run(`r${n}`, n, { channel_id: `c${n}` })));
  const { pages, items } = galleryPage(many, 1);
  assert.ok(pages > 1 && items.length < many.length);
  const all = Array.from({ length: pages }, (_, n) => galleryPage(many, n + 1).items).flat();
  assert.deepEqual(
    all.map(({ run }) => run.id),
    Array.from({ length: 41 }, (_, i) => `r${40 - i}`)
  );
  assert.equal(galleryPage(many.slice(0, 2), pages).page, 1);
});

test('monitor rate keeps the newest 10 native non-running retention window, excluding stopped and legacy from completed/(completed+failed)', () => {
  const mixed = [
    // 12 decisive native runs plus a newer stopped one. Newest 10 native non-running =
    // stopped-native + 8 completed + fail-new-1 (fail-new-2/old fall outside retention).
    ...Array.from({ length: 8 }, (_, i) => run(`ok-${i}`, 20 + i, { native: true, status: 'completed' })),
    run('fail-new-1', 19, { native: true, status: 'failed', error: 'HTTP 429' }),
    run('fail-new-2', 18, { native: true, status: 'failed', error: 'HTTP 502' }),
    run('fail-old-1', 5, { native: true, status: 'failed', error: 'old-1' }),
    run('fail-old-2', 4, { native: true, status: 'failed', error: 'old-2' }),
    // Excluded from rate window: running, legacy (native missing or false); stopped is in retention but not counted.
    run('stopped-native', 30, { native: true, status: 'stopped', artifact: false }),
    run('running-native', 31, { native: true, status: 'running', artifact: false, phase: 'request', requests: 2 }),
    run('legacy-ok', 32, { status: 'completed', artifact: true }),
    run('legacy-fail', 33, { native: false, status: 'failed', artifact: false, error: 'legacy' }),
  ];
  const rate = computeNativeMonitorRate(mixed);
  assert.deepEqual(rate, { completed: 8, failed: 1, total: 9, ratio: 8 / 9 });

  // Target with only stopped + legacy runs has null rate (never fake 0%)
  assert.deepEqual(
    computeNativeMonitorRate([
      run('only-stopped', 10, { native: true, status: 'stopped', artifact: false }),
      run('only-legacy', 11, { status: 'completed' }),
    ]),
    { completed: 0, failed: 0, total: 0, ratio: null }
  );

  // buildStatusTargets keeps distinct account IDs separate even with identical channel label + model
  const status = buildStatusTargets(
    [
      ...mixed,
      run('acct2-ok', 25, { channel_id: 'alpha-2', channel: 'Alpha', model: 'Model-X', native: true, status: 'completed' }),
      run('legacy-only-work', 1, { channel_id: 'legacy-ch', channel: 'LegacyCh', model: 'Old', artifact: true }),
    ],
    [schedule('sched-only', { channel_id: 'beta', channel: 'Beta', model: 'Model-Y', interval_minutes: 120 })]
  );
  assert.equal(status.duplicateLabels.has('Alpha'), true);
  assert.equal(status.legacyWorkCount, 2); // legacy-ok + legacy-only-work
  assert.deepEqual(
    status.rows.map((r) => [r.channel_id, r.model, r.rate.ratio, r.schedules.length]),
    [
      ['alpha', 'Model-X', 8 / 9, 0],
      ['beta', 'Model-Y', null, 1],
      ['alpha-2', 'Model-X', 1, 0],
    ]
  );
  const { counts } = filterStatusTargets(status.rows, '', 'all');
  assert.deepEqual(counts, { all: 3, running: 1, scheduled: 1, failed: 0 });
});

test('unrun targets survive without history, sharing run counts but not schedule state across groups', () => {
  const a = { channel_id: 'a', channel: 'Renamed', model: 'X', cli: 'codex' };
  const b = { ...a, channel_id: 'b' };
  const groups = [
    { name: 'Evening', enabled: false, targets: [a, b] },
    { name: 'Morning', enabled: true, targets: [a] },
  ];
  const { rows, duplicateLabels } = buildStatusTargets(
    [run('ok', 1, { ...a, channel: 'Old', native: true, status: 'completed' })],
    [],
    groups
  );
  assert.deepEqual(
    rows.map((r) => [r.channel_id, r.channel, r.rate.total]),
    [
      ['a', 'Renamed', 1],
      ['b', 'Renamed', 0],
    ]
  );
  assert.ok(duplicateLabels.has('Renamed'));
  assert.deepEqual(
    filterStatusTargets(rows, 'evening', 'all').rows.map((r) => r.channel_id),
    ['a', 'b']
  );
  assert.deepEqual(
    filterStatusTargets(rows, '', 'scheduled').rows.map((r) => r.channel_id),
    ['a']
  );
  assert.deepEqual(filterStatusTargets(rows, '', 'failed').rows, []);
});

test('keepalive rotation preserves separate models, manual history and single-channel schedules', () => {
  const a = { channel_id: 'a', channel: 'Alpha', model: 'X', cli: 'codex' };
  const b = { ...a, channel_id: 'b', channel: 'Beta' };
  const c = { ...a, model: 'Y' };
  const group = { name: 'Reports', enabled: false, targets: [a, b, c] };
  const history = [run('r', 1, { ...a, native: true, status: 'completed', task_category: 'Reports', artifact: false })];
  const timers = [schedule('single', b)];
  const paused = buildStatusTargets(history, timers, [group]).rows;
  assert.equal(filterStatusTargets(paused, 'Reports', 'all').counts.all, 3);
  assert.deepEqual(
    filterStatusTargets(paused, '', 'scheduled').rows.map((row) => row.channel),
    ['Beta']
  );
  assert.deepEqual(
    paused.filter((row) => row.rate.completed).map((row) => row.model),
    ['X']
  );
  const live = buildStatusTargets(history, timers, [{ ...group, enabled: true }]).rows;
  assert.equal(filterStatusTargets(live, 'Reports', 'scheduled').counts.scheduled, 3);
  const afterDelete = buildStatusTargets(history, timers, []).rows;
  assert.deepEqual(filterStatusTargets(afterDelete, '', 'all').counts, { all: 2, running: 0, scheduled: 1, failed: 0 });
});

test('polling slows down when idle and schedule intervals enforce 15..10080 minutes', () => {
  const idle = { available: true, clients: { claude: true, codex: true }, active_windows: 0, runs: [], schedules: [] };
  const activeRun = { ...idle, runs: [run('r1', 1, { status: 'running', native: true })] };
  const activeWin = { ...idle, active_windows: 1 };
  assert.ok(benchPollInterval(activeRun, 'status') < benchPollInterval(idle, 'status'));
  assert.equal(benchPollInterval(activeWin, 'status'), benchPollInterval(activeRun, 'status'));
  assert.ok(benchPollInterval(activeRun, 'works') < benchPollInterval(idle, 'works'));
  assert.equal(benchPollInterval(idle, 'none'), false);

  assert.equal(isValidScheduleInterval(14), false);
  assert.equal(isValidScheduleInterval(15), true);
  assert.equal(isValidScheduleInterval(60.5), false);
  assert.equal(isValidScheduleInterval(10080), true);
  assert.equal(isValidScheduleInterval(10081), false);
});

test('route search validation, legacy /bench?view=gallery migration, and localhost/owner gating', async (t) => {
  const validateBench = BenchRoute.options.validateSearch;
  assert.deepEqual(validateBench({}), {});
  assert.deepEqual(validateBench({ view: 'gallery' }), { view: 'gallery' });
  assert.deepEqual(validateBench({ run: 'r-1', view: 'gallery' }), { run: 'r-1', view: 'gallery' });
  assert.deepEqual(validateBench({ run: 'r-1', view: 'other' }), { run: 'r-1' });
  assert.deepEqual(validateBench({ run: '', view: 'gallery' }), { view: 'gallery' });

  const validateWorks = BenchWorksRoute.options.validateSearch;
  assert.deepEqual(validateWorks({ run: 'r-1', channel: 'c-1', model: 'm-1' }), {
    run: 'r-1',
    channel: 'c-1',
    model: 'm-1',
  });
  assert.deepEqual(validateWorks({ run: '', channel: 42 }), {});

  const client = new rq.QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  const owner = { id: 'owner', firstName: 'Owner', email: 'o@example.com', isOwner: true, scopes: ['*'], projects: [] };
  const member = { id: 'member', firstName: 'Member', email: 'm@example.com', isOwner: false, scopes: ['read_channels'], projects: [] };
  const wrap = (node, router) =>
    h(rq.QueryClientProvider, { client }, h(I18nextProvider, { i18n }, h(RouterContextProvider, { router }, node)));

  t.after(() => {
    window.location = { hostname: 'localhost', origin: 'http://localhost:5173' };
    useAuthStore.getState().auth.reset();
    client.clear();
  });

  // 1. Legacy /bench?view=gallery&run=r-1 migrates to /bench-works?run=r-1 for localhost owner.
  window.location = { hostname: 'localhost', origin: 'http://localhost:5173' };
  client.setQueryData(['me'], owner);
  useAuthStore.getState().auth.setAccessToken('tok');
  useAuthStore.getState().auth.setUser(owner);
  // In production the generated route tree injects these route IDs.
  Object.defineProperty(BenchRoute, 'id', { value: '/_authenticated/bench', configurable: true });
  Object.defineProperty(BenchWorksRoute, 'id', { value: '/_authenticated/bench-works', configurable: true });
  const legacyRouter = makeRouter('/bench?view=gallery&run=r-1');
  await legacyRouter.load();
  let benchBranch;
  function InspectBenchRoute() {
    const outer = BenchRoute.options.component();
    benchBranch = outer?.props?.children;
    return null;
  }
  renderToStaticMarkup(wrap(h(InspectBenchRoute), legacyRouter));
  assert.equal(benchBranch.type, Navigate);
  assert.equal(benchBranch.props.to, '/bench-works');
  assert.deepEqual(benchBranch.props.search, { run: 'r-1' });
  assert.equal(benchBranch.props.replace, true);

  // 2. Sidebar exposes both /bench and /bench-works to localhost owner, hides from non-owner, and hides outside localhost.
  function readSidebarUrls() {
    let urls = [];
    function Probe() {
      const data = useAvailableSidebarData();
      urls = data.navGroups.flatMap((g) => g.items.map((item) => item.url));
      return null;
    }
    renderToStaticMarkup(wrap(h(Probe), legacyRouter));
    return urls;
  }
  const ownerLocalUrls = readSidebarUrls();
  assert.ok(ownerLocalUrls.includes('/bench'));
  assert.ok(ownerLocalUrls.includes('/bench-works'));
  assert.ok(ownerLocalUrls.includes('/keepalive'));

  client.setQueryData(['me'], member);
  useAuthStore.getState().auth.setUser(member);
  const memberLocalUrls = readSidebarUrls();
  assert.equal(memberLocalUrls.includes('/bench'), false);
  assert.equal(memberLocalUrls.includes('/bench-works'), false);
  assert.equal(memberLocalUrls.includes('/keepalive'), false);

  window.location = { hostname: 'axo.example', origin: 'https://axo.example' };
  client.setQueryData(['me'], owner);
  useAuthStore.getState().auth.setUser(owner);
  const remoteUrls = readSidebarUrls();
  assert.equal(remoteUrls.includes('/bench'), false);
  assert.equal(remoteUrls.includes('/bench-works'), false);
  assert.equal(remoteUrls.includes('/keepalive'), false);

  // Outside localhost, both route components redirect straight to '/'.
  let remoteBench, remoteWorks;
  function InspectRemoteBench() {
    remoteBench = BenchRoute.options.component();
    return null;
  }
  const worksRouter = makeRouter('/bench-works');
  await worksRouter.load();
  function InspectRemoteWorks() {
    remoteWorks = BenchWorksRoute.options.component();
    return null;
  }
  renderToStaticMarkup(wrap(h(InspectRemoteBench), legacyRouter));
  renderToStaticMarkup(wrap(h(InspectRemoteWorks), worksRouter));
  assert.equal(remoteBench.type, Navigate);
  assert.equal(remoteBench.props.to, '/');
  assert.equal(remoteWorks.type, Navigate);
  assert.equal(remoteWorks.props.to, '/');
});

test('score changes synchronize across card, preview, and windows, migrate legacy 1..5 to 2..10 once, and clear on repeat click', async (t) => {
  const { benchScoreKey, formatBenchScore, parseBenchScore } = await vite.ssrLoadModule('/src/features/axo-bench/data.ts');
  storage.clear();
  const scope = { projectId: 'project', userId: 'owner' };
  const scoreKey = benchScoreKey(scope, 'latest-work');
  const otherKey = benchScoreKey(scope, 'other-work');

  // Legacy 1..5 scales proportionally to 2..10; explicit N/10 values never double again.
  for (const legacy of [1, 2, 3, 4, 5]) {
    const scaled = legacy * 2;
    assert.equal(parseBenchScore(String(legacy)), scaled);
    assert.equal(parseBenchScore(formatBenchScore(scaled)), scaled);
    assert.equal(parseBenchScore(formatBenchScore(legacy)), legacy);
  }
  for (const invalid of [null, '', '0', '6', '10', '0/10', '11/10', '3/5', 'abc']) {
    assert.equal(parseBenchScore(invalid), 0);
  }

  let root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  let cardTree, previewTree;
  function Pair({ id = 'latest-work' }) {
    cardTree = Score({ scope, id, compact: true });
    previewTree = Score({ scope, id });
    return null;
  }
  const wrap = (node) => h(I18nextProvider, { i18n }, node);
  t.after(async () => {
    await act(async () => root.unmount());
    storage.clear();
  });

  // 1. Legacy 2/5 scales to 4/10 and migrates in storage without doubling to 8 on remount.
  storage.setItem(scoreKey, '2');
  await act(async () => root.render(wrap(h(Pair))));
  const star = (tree, value) => findNode(tree, (n) => n.props?.['aria-label'] === `${value} out of 10`);
  for (let v = 1; v <= 10; v++) {
    assert.ok(star(cardTree, v));
    assert.ok(star(previewTree, v));
  }
  assert.equal(star(cardTree, 11), undefined);
  assert.equal(star(cardTree, 4).props['aria-pressed'], true);
  assert.equal(star(previewTree, 4).props['aria-pressed'], true);
  assert.equal(storage.getItem(scoreKey), '4/10');

  await act(async () => root.unmount());
  root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  await act(async () => root.render(wrap(h(Pair))));
  assert.equal(star(cardTree, 4).props['aria-pressed'], true);
  assert.equal(star(cardTree, 8).props['aria-pressed'], false);
  assert.equal(storage.getItem(scoreKey), '4/10');

  // 2. Repeat click cancels migrated score; new 1..5 score stays exact across remounts; 10-star syncs across instances.
  await act(async () => star(previewTree, 4).props.onClick());
  assert.equal(star(cardTree, 4).props['aria-pressed'], false);
  assert.equal(star(previewTree, 4).props['aria-pressed'], false);
  assert.equal(storage.getItem(scoreKey), null);

  await act(async () => star(cardTree, 3).props.onClick());
  assert.equal(star(cardTree, 3).props['aria-pressed'], true);
  assert.equal(star(previewTree, 3).props['aria-pressed'], true);
  assert.equal(storage.getItem(scoreKey), '3/10');

  await act(async () => root.unmount());
  root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  await act(async () => root.render(wrap(h(Pair))));
  assert.equal(star(cardTree, 3).props['aria-pressed'], true);
  assert.equal(star(cardTree, 6).props['aria-pressed'], false);

  await act(async () => star(cardTree, 9).props.onClick());
  assert.equal(star(cardTree, 9).props['aria-pressed'], true);
  assert.equal(star(previewTree, 9).props['aria-pressed'], true);
  assert.equal(storage.getItem(scoreKey), '9/10');

  // 3. Cross-window storage events synchronize updates, clears, and ignore unrelated keys.
  storage.setItem(otherKey, '10/10');
  await act(async () => {
    window.dispatchEvent(Object.assign(new Event('storage'), { key: otherKey }));
  });
  assert.equal(star(cardTree, 9).props['aria-pressed'], true);

  storage.setItem(scoreKey, '7/10');
  await act(async () => {
    window.dispatchEvent(Object.assign(new Event('storage'), { key: scoreKey }));
  });
  assert.equal(star(cardTree, 7).props['aria-pressed'], true);
  assert.equal(star(previewTree, 7).props['aria-pressed'], true);

  storage.removeItem(scoreKey);
  await act(async () => {
    window.dispatchEvent(Object.assign(new Event('storage'), { key: scoreKey }));
  });
  assert.equal(star(cardTree, 7).props['aria-pressed'], false);
  assert.equal(star(previewTree, 7).props['aria-pressed'], false);

  storage.setItem(scoreKey, '5');
  await act(async () => {
    window.dispatchEvent(Object.assign(new Event('storage'), { key: scoreKey }));
  });
  assert.equal(star(cardTree, 10).props['aria-pressed'], true);
  assert.equal(storage.getItem(scoreKey), '10/10');

  storage.clear();
  await act(async () => {
    window.dispatchEvent(Object.assign(new Event('storage'), { key: null }));
  });
  assert.equal(star(cardTree, 10).props['aria-pressed'], false);
  assert.equal(star(previewTree, 10).props['aria-pressed'], false);

  // 4. Read-only storage failure during legacy migration still displays scaled score without losing it.
  storage.setItem(scoreKey, '3');
  const origSetItem = storage.setItem;
  storage.setItem = () => {
    throw new Error('quota exceeded');
  };
  try {
    await act(async () => root.unmount());
    root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
    await act(async () => root.render(wrap(h(Pair))));
    assert.equal(star(cardTree, 6).props['aria-pressed'], true);
    assert.equal(storage.getItem(scoreKey), '3');
  } finally {
    storage.setItem = origSetItem;
  }
});

test('gallery mounts zero iframes or artifact fetches until opened, distinguishes duplicate account labels, and removes dead /bench links', async (t) => {
  const scope = { projectId: 'project', userId: 'owner' };
  const calls = [];
  t.mock.method(globalThis, 'fetch', (url) => {
    calls.push(url);
    return Promise.resolve(Response.json({ html: '<main>ok</main>' }));
  });
  const client = new rq.QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  const router = makeRouter('/bench-works');
  await router.load();
  let tree, modal, frame;
  function Probe({ list, state }) {
    tree = Gallery({ scope, runs: list, state, onChange: () => {}, onDelete: () => {} });
    const preview = findNode(tree, (n) => n.props?.run && n.props?.onSelect);
    return preview ? h(PreviewProbe, { preview }) : null;
  }
  function PreviewProbe({ preview }) {
    modal = preview.type(preview.props);
    const artifact = findNode(modal, (n) => n.type === Artifact);
    return artifact ? h(ArtifactProbe, { ...artifact.props, key: artifact.key }) : null;
  }
  function ArtifactProbe(props) {
    frame = Artifact(props);
    return null;
  }
  const wrap = (node) => h(rq.QueryClientProvider, { client }, h(I18nextProvider, { i18n }, h(RouterContextProvider, { router }, node)));
  t.after(async () => {
    await act(async () => root.unmount());
    client.clear();
  });
  await act(async () => root.render(wrap(h(Probe, { list: [], state: initialGallery }))));
  assert.match(renderToStaticMarkup(wrap(tree)), /No history yet/);
  await act(async () => root.render(wrap(h(Probe, { list: runs, state: initialGallery }))));
  const cardsHtml = renderToStaticMarkup(wrap(tree));
  assert.doesNotMatch(cardsHtml, /<iframe/i);
  assert.doesNotMatch(cardsHtml, /href="\/bench\?run=/);
  assert.deepEqual(calls, []);
  assert.match(cardsHtml, /CLI timeout/);
  assert.match(cardsHtml, /Failed · Work saved/);
  assert.match(cardsHtml, /01-landing\.txt/);
  assert.match(cardsHtml, /data-bench-account-id="alpha"/);
  assert.match(cardsHtml, /data-bench-account-id="same-name"/);
  assert.match(cardsHtml, /data-testid="bench-delete-partial"/);
  assert.match(cardsHtml, /data-testid="bench-delete-failed"/);
  assert.match(cardsHtml, /data-testid="bench-delete-latest-work"/);
  assert.match(cardsHtml, /data-testid="bench-delete-empty"/);
  assert.doesNotMatch(cardsHtml, /data-testid="bench-delete-pending"/);
  const withoutWorks = renderToStaticMarkup(
    wrap(h(Gallery, { scope, runs, state: { ...initialGallery, filter: 'missing' }, onChange: () => {}, onDelete: () => {} }))
  );
  assert.match(withoutWorks, /data-testid="bench-delete-stopped"/);
  assert.match(cardsHtml, /This run finished without delivering a previewable complete HTML work/);

  const previewBtn = findNode(tree, (n) => n.props?.onClick && renderToStaticMarkup(wrap(n)).includes('View work'));
  assert.ok(previewBtn);
  await act(async () => previewBtn.props.onClick({ currentTarget: null }));
  assert.deepEqual(calls, ['/admin/axo/bench/latest-work/artifact']);
  const previewDelete = () => findNode(modal, (n) => n.props?.run && 'onDelete' in n.props);
  assert.equal(previewDelete().props.run.id, 'latest-work');
  assert.equal(findNode(frame, (n) => n.type === 'iframe').props.sandbox, 'allow-scripts');
  const next = findNode(modal, (n) => n.props?.['aria-label'] === 'Next work');
  await act(async () => next.props.onClick());
  assert.deepEqual(calls, ['/admin/axo/bench/latest-work/artifact', '/admin/axo/bench/partial/artifact']);
  assert.equal(previewDelete().props.run.id, 'partial');
  await act(async () => modal.props.onOpenChange(false));
  assert.equal(
    findNode(tree, (n) => n.props?.run && n.props?.onSelect),
    undefined
  );
});

test('rotation labels follow the saved clients rather than the first channel or an outdated count', () => {
  const targets = Array.from({ length: 12 }, (_, i) => ({ channel: `频道 ${i + 1}`, cli: 'codex' }));
  assert.equal(keepaliveGroupName(targets), 'Codex CLI 分组');
  assert.equal(keepaliveGroupName([{ channel: '另一站', model: 'gpt-6.3-astra', cli: 'claude' }]), 'Claude Code 分组');
  assert.equal(keepaliveGroupName([...targets, { cli: 'claude' }]), 'Codex CLI / Claude Code 分组');
  assert.equal(keepaliveGroupName([{ cli: 'claude' }, ...targets]), 'Codex CLI / Claude Code 分组');
  const original = { name: '频道 2 等 7 个目标', targets };
  assert.equal(groupNameOverride(original, true), '');
  assert.equal(groupNameOverride({ ...original, name: 'Codex CLI 分组' }, true), '');
  assert.equal(groupNameOverride({ ...original, name: '我的夜间轮询' }, true), '我的夜间轮询');
  assert.equal(groupNameOverride(original, false), original.name);
});

test('progress separates CLI prompts, complete replies and tool calls, including partial and legacy records', () => {
  const counts = (fields) => progressCounts(run('live', 2, { native: true, requests: 22, task_message_count: 2, ...fields }));
  assert.deepEqual(counts({ responses: 22, tool_rounds: 19, tool_calls_known: true, tool_calls: 20 }), {
    requests: 2,
    responses: 22,
    toolCalls: 20,
  });
  assert.deepEqual(counts({ status: 'failed', messages_sent: 1, responses: 7, tool_rounds: 6 }), {
    requests: 1,
    responses: 7,
    toolCalls: undefined,
  });
  assert.deepEqual(counts({ status: 'running', messages_sent: 0, requests: 0 }), { requests: 0, responses: 0, toolCalls: 0 });
  assert.equal(counts({ status: 'failed', requests: 5 }).requests, undefined);
  assert.equal(counts({ responses: 1, tool_calls: 0, tool_calls_known: true }).toolCalls, 0);
});

test('/bench renders monitor-like status without output/preview, keeps controls stable across polls, and supports opt-in schedule mutations', async (t) => {
  const scope = { projectId: 'project', userId: 'owner' };
  const initialIndex = {
    available: true,
    clients: { claude: true, codex: true },
    active_windows: 1,
    runs: [
      run('run-active', 10, {
        channel_id: 'acct-1',
        channel: 'Shared',
        model: 'gpt-5',
        native: true,
        status: 'running',
        artifact: false,
        question: '02-solar-system.txt',
        phase: 'waiting',
        requests: 3,
        messages_sent: 1,
        responses: 2,
        tool_rounds: 1,
        tool_calls: 4,
        tool_calls_known: true,
        http_status: 200,
        scheduled: true,
      }),
      run('run-ok', 9, {
        channel_id: 'acct-1',
        channel: 'Shared',
        model: 'gpt-5',
        native: true,
        status: 'completed',
        artifact: true,
        question: '01-dashboard.txt',
        requests: 4,
        responses: 4,
      }),
      run('run-fail', 8, {
        channel_id: 'acct-2',
        channel: 'Shared',
        model: 'gpt-5',
        native: true,
        status: 'failed',
        artifact: false,
        question: '01-dashboard.txt',
        error: 'upstream 429 rate limited',
        requests: 1,
        responses: 0,
        http_status: 429,
      }),
      run('earlier-fail', 7, {
        channel_id: 'acct-2',
        channel: 'Shared',
        model: 'gpt-5',
        native: true,
        status: 'failed',
        artifact: false,
        error: 'earlier timeout',
      }),
      run('retired-model', 6, {
        channel_id: 'acct-retired',
        channel: 'Retired model',
        model: 'gpt-6.1-sol',
        native: true,
        status: 'failed',
        artifact: false,
        error: 'HTTP 404',
      }),
      run('disabled-channel', 5.5, {
        channel_id: 'acct-disabled',
        channel: 'Disabled route',
        model: 'gpt-5',
        native: true,
        status: 'completed',
        artifact: true,
      }),
      run('legacy-archive', 1, {
        channel_id: 'acct-2',
        channel: 'Shared',
        model: 'gpt-5',
        status: 'completed',
        artifact: true,
      }),
    ],
    schedules: [
      schedule('sched-1', {
        channel_id: 'acct-1',
        channel: 'Shared',
        model: 'gpt-5',
        cli: 'codex',
        interval_minutes: 60,
        error: 'last trigger delayed',
      }),
    ],
  };
  const keepaliveIndex = {
    ...initialIndex,
    library_revision: 'bank-v1',
    runs: initialIndex.runs.map((item) =>
      item.id === 'run-active'
        ? { ...item, question: 'private-paper.pdf · 任务 1', task_id: 'keepalive-paper', task_number: 1, task_category: '论文' }
        : item.id === 'run-fail'
          ? { ...item, task_id: 'removed', task_number: 1, task_category: '交通系统', task_message_count: 2 }
          : item
    ),
    library: {
      papers: [{ id: 'paper-id', name: 'private-paper.pdf' }],
      tasks: ['【论文 · 研究问题与方法核查】\n逐条核对证据'],
      requires_paper: [true],
      task_ids: ['keepalive-paper'],
      task_categories: ['论文'],
      follow_up_messages: [[]],
    },
    groups: [
      {
        id: 'rotation',
        name: 'Unified rotation',
        enabled: true,
        interval_minutes: 60,
        next_at: new Date(Date.UTC(2026, 0, 21, 0, 0)).toISOString(),
        next_index: 0,
        targets: [{ channel_id: 'acct-2', channel: 'Shared', model: 'gpt-5', cli: 'codex' }],
      },
    ],
  };

  const requests = [];
  t.mock.method(globalThis, 'fetch', async (url, options = {}) => {
    const method = options.method ?? 'GET';
    requests.push([method, url, options.body ? JSON.parse(options.body) : undefined]);
    if (method === 'GET' && url === '/admin/axo/bench') return Response.json(initialIndex);
    if (method === 'GET' && url === '/admin/axo/bench/keepalive') return Response.json(keepaliveIndex);
    if (method === 'GET' && url === '/admin/axo/bench/keepalive?library_revision=bank-v1') {
      return Response.json({ ...keepaliveIndex, library: undefined });
    }
    if (method === 'POST' && url === '/admin/graphql') {
      const enabledStatuses = ['enabled', 'disabled'];
      assert.deepEqual(options.body && JSON.parse(options.body).variables?.input?.where?.statusIn, enabledStatuses);
      return Response.json({
        data: {
          queryChannels: {
            edges: [
              {
                node: {
                  id: 'acct-1',
                  name: 'Shared',
                  type: 'openai',
                  status: 'enabled',
                  defaultTestModel: 'gpt-5',
                  supportedModels: ['gpt-5'],
                },
              },
              {
                node: {
                  id: 'acct-2',
                  name: 'Shared',
                  type: 'openai',
                  status: 'enabled',
                  defaultTestModel: 'gpt-5',
                  supportedModels: ['gpt-5'],
                },
              },
              {
                node: {
                  id: 'acct-retired',
                  name: 'Retired model',
                  type: 'openai_responses',
                  status: 'enabled',
                  defaultTestModel: 'gpt-6.3-astra',
                  supportedModels: ['gpt-6.3-astra'],
                },
              },
              {
                node: {
                  id: 'acct-disabled',
                  name: 'Disabled route',
                  type: 'openai_responses',
                  status: 'disabled',
                  defaultTestModel: 'removed-model',
                  supportedModels: ['gpt-5'],
                },
              },
            ],
            pageInfo: { hasNextPage: false, endCursor: null },
          },
        },
      });
    }
    if (method === 'POST' && url === '/admin/axo/bench/launch') {
      return Response.json({ id: 'launched-1', channel: 'Shared', model: 'gpt-5', cli: 'codex' });
    }
    if (method === 'POST' && (url === '/admin/axo/bench/schedules' || url === '/admin/axo/bench/keepalive/schedules')) {
      const body = JSON.parse(options.body);
      return Response.json({
        id: 'sched-new',
        channel_id: body.channel_id,
        channel: 'Shared',
        model: body.model,
        cli: body.cli,
        interval_minutes: body.interval_minutes,
        next_at: new Date(Date.UTC(2026, 0, 21, 0, 0)).toISOString(),
      });
    }
    if (method === 'DELETE' && (url === '/admin/axo/bench/schedules/sched-1' || url === '/admin/axo/bench/keepalive/schedules/sched-1')) {
      return new Response(null, { status: 204 });
    }
    return Response.json({ error: 'unexpected' }, { status: 500 });
  });

  const client = new rq.QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: Infinity }, mutations: { gcTime: Infinity } },
  });
  const owner = { id: scope.userId, firstName: 'Owner', email: 'o@example.com', isOwner: true, scopes: ['*'], projects: [] };
  client.setQueryData(['me'], owner);
  useAuthStore.getState().auth.setAccessToken('tok');
  useAuthStore.getState().auth.setUser(owner);
  projects.getState().setSelectedProjectId(scope.projectId);
  const router = makeRouter('/bench');
  await router.load();
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  let worksRoot;
  let tree;
  function findRowNode(node, channelId, model) {
    if (!isValidElement(node)) return undefined;
    if (node.props?.row?.channel_id === channelId && node.props?.row?.model === model && typeof node.props?.onRun === 'function') {
      return node;
    }
    for (const child of Children.toArray(node.props?.children)) {
      const found = findRowNode(child, channelId, model);
      if (found) return found;
    }
    return undefined;
  }
  function Shell({ keepalive }) {
    const page = BenchPage({ keepalive });
    return h(Body, { key: page.key, element: page });
  }
  function Body({ element }) {
    tree = element.type(element.props);
    return null;
  }
  const wrap = (node) => h(rq.QueryClientProvider, { client }, h(I18nextProvider, { i18n }, h(RouterContextProvider, { router }, node)));
  t.after(async () => {
    if (worksRoot) await act(async () => worksRoot.unmount());
    await act(async () => root.unmount());
    useAuthStore.getState().auth.reset();
    client.clear();
  });

  await act(async () => root.render(wrap(h(Shell))));
  await act(async () => {
    await client.refetchQueries({ queryKey: ['bench', scope, 'channels'] });
  });
  const controlsBefore = findNode(tree, (n) => n.type === BenchControls);
  assert.ok(controlsBefore);

  const html = renderToStaticMarkup(wrap(tree));
  assert.match(html, /data-testid="bench-launch"/);
  // No output preview, no iframes, no artifact fetches on /bench.
  assert.doesNotMatch(html, /<iframe/i);
  assert.equal(
    requests.some(([, url]) => url.includes('/artifact')),
    false
  );
  // Active banner with phase, question, and observed request counters (no numeric progress percentage).
  assert.match(html, /data-bench-active-banner="true"/);
  assert.match(html, /data-bench-phase="waiting"/);
  assert.match(html, /02-solar-system\.txt/);
  assert.match(html, /Sent 1 · Replies 2 · Tool calls 4/);
  assert.doesNotMatch(html, /HTTP 200|Req 3|OK 2|Tools 1/);
  // Distinct account IDs with same label stay separate and display #id badges.
  assert.match(html, /data-bench-channel-id="acct-1"/);
  assert.match(html, /data-bench-channel-id="acct-2"/);
  assert.match(html, /data-bench-channel-id="acct-retired"/);
  assert.match(html, /History only/);
  assert.match(html, /data-testid="bench-row-run-acct-retired:gpt-6.1-sol"[^>]*disabled/);
  assert.doesNotMatch(html, /data-testid="bench-row-run-acct-disabled:gpt-5"[^>]*disabled/);
  assert.match(html, /Ordinary routing off/);
  assert.match(html, /data-testid="bench-row-run-acct-disabled:gpt-5"/);
  assert.match(html, /data-bench-account-id="acct-1"/);
  assert.match(html, /data-bench-account-id="acct-2"/);
  assert.doesNotMatch(html, /#(?:[0-9]|acct-)/);
  // The regular bench still shows the failure reason and schedule error inline.
  assert.match(html, /data-bench-failure-reason="true"[^>]*>[^]*?upstream 429 rate limited/);
  assert.match(html, /last trigger delayed/);
  // Link to AXO Works exists without embedding gallery inside /bench.
  assert.match(html, /href="\/bench-works"/);

  // The visible failure offers a labeled delete without expanding history. Inspecting a
  // different attempt must not leave a second delete targeting the latest failure.
  const statusHtml = () => renderToStaticMarkup(wrap(tree));
  const inspect = (account, id) => act(async () => findRowNode(tree, account, 'gpt-5').props.onInspectRun(id));
  assert.match(html, /data-testid="bench-delete-run-fail"[^>]*>[^]*?Delete<\/button>/);
  assert.doesNotMatch(html, /data-testid="bench-delete-(earlier-fail|run-active|run-ok)"/);
  await inspect('acct-2', 'run-fail');
  assert.equal(statusHtml().match(/data-testid="bench-delete-run-fail"/g)?.length, 1);
  await inspect('acct-2', 'earlier-fail');
  const historyHtml = statusHtml();
  assert.match(historyHtml, /data-testid="bench-delete-earlier-fail"/);
  assert.doesNotMatch(historyHtml, /data-testid="bench-delete-run-fail"/);
  await inspect('acct-1', 'run-active');
  const activeHtml = statusHtml();
  assert.doesNotMatch(activeHtml, /data-testid="bench-delete-run-active"/);
  assert.match(activeHtml, /data-testid="bench-delete-run-fail"/);
  assert.equal(
    requests.some(([method]) => method === 'DELETE'),
    false
  );
  // Manual row launch calls POST /launch only (never touches /schedules).
  // acct-1 is active (per (channel, model) backend busy), so launch the idle acct-2 row.
  const acct2Row = findRowNode(tree, 'acct-2', 'gpt-5');
  assert.ok(acct2Row);
  const retiredRow = findRowNode(tree, 'acct-retired', 'gpt-6.1-sol');
  assert.ok(retiredRow);
  assert.equal(retiredRow.props.available, false);
  const postsBeforeRetiredRun = requests.filter(([method, url]) => method === 'POST' && url === '/admin/axo/bench/launch').length;
  await act(async () => retiredRow.props.onRun());
  assert.equal(requests.filter(([method, url]) => method === 'POST' && url === '/admin/axo/bench/launch').length, postsBeforeRetiredRun);
  const disabledRow = findRowNode(tree, 'acct-disabled', 'gpt-5');
  assert.equal(disabledRow.props.available, true);
  await act(async () => {
    disabledRow.props.onRun();
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  assert.ok(
    requests.some(
      ([method, url, body]) =>
        method === 'POST' && url === '/admin/axo/bench/launch' && body?.channel_id === 'acct-disabled' && body?.model === 'gpt-5'
    )
  );
  await act(async () => {
    acct2Row.props.onRun();
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  assert.ok(
    requests.some(([m, u, b]) => m === 'POST' && u === '/admin/axo/bench/launch' && b?.channel_id === 'acct-2' && b?.model === 'gpt-5')
  );
  assert.equal(
    requests.some(([m, u]) => m === 'POST' && u === '/admin/axo/bench/schedules'),
    false
  );

  // The active schedule has a clear on/off switch; turning it off removes only the schedule.
  const acct1Row = findRowNode(tree, 'acct-1', 'gpt-5');
  assert.ok(acct1Row);
  assert.equal(acct1Row.props.row.schedules[0].id, 'sched-1');
  assert.match(statusHtml(), /data-testid="bench-schedule-stop-sched-1"/);
  assert.match(statusHtml(), /aria-label="Stop schedule: Shared · gpt-5"/);
  await act(async () => {
    acct1Row.props.onStopSchedule('sched-1');
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  assert.ok(requests.some(([m, u]) => m === 'DELETE' && u === '/admin/axo/bench/schedules/sched-1'));
  const afterStop = client.getQueryData(['bench', scope, 'index']);
  assert.equal(afterStop.schedules.length, 0);
  assert.equal(afterStop.runs.length, initialIndex.runs.length);

  // Opening opt-in inline schedule editor on acct-2 and saving posts POST /schedules with interval_minutes.
  await act(async () => acct2Row.props.onToggleScheduleEditor());
  const acct2Editing = findRowNode(tree, 'acct-2', 'gpt-5');
  assert.equal(acct2Editing.props.editingSchedule, true);
  await act(async () => {
    acct2Editing.props.onSaveSchedule(360, 'codex');
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  assert.ok(
    requests.some(
      ([m, u, b]) =>
        m === 'POST' &&
        u === '/admin/axo/bench/schedules' &&
        b?.channel_id === 'acct-2' &&
        b?.model === 'gpt-5' &&
        b?.interval_minutes === 360
    )
  );
  const disabledRowAfterRun = findRowNode(tree, 'acct-disabled', 'gpt-5');
  await act(async () => disabledRowAfterRun.props.onToggleScheduleEditor());
  const disabledEditing = findRowNode(tree, 'acct-disabled', 'gpt-5');
  await act(async () => {
    disabledEditing.props.onSaveSchedule(720, 'codex');
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  assert.ok(
    requests.some(
      ([m, u, b]) =>
        m === 'POST' &&
        u === '/admin/axo/bench/schedules' &&
        b?.channel_id === 'acct-disabled' &&
        b?.model === 'gpt-5' &&
        b?.interval_minutes === 720
    )
  );

  // A finished CLI can stay open while other jobs run, and after all jobs finish.
  await act(async () => {
    client.setQueryData(['bench', scope, 'index'], { ...afterStop, active_windows: 2 });
  });
  const mixed = statusHtml();
  assert.match(mixed, /1 running/);
  assert.match(mixed, /2 native window/);
  const finished = afterStop.runs.map((item) => (item.status === 'running' ? { ...item, status: 'completed', phase: undefined } : item));
  await act(async () => {
    client.setQueryData(['bench', scope, 'index'], { ...afterStop, runs: finished, active_windows: 1 });
  });
  const leftOpen = statusHtml();
  assert.doesNotMatch(leftOpen, /data-bench-active-banner/);
  assert.match(leftOpen, /1 native window/);
  await act(async () => {
    client.setQueryData(['bench', scope, 'index'], { ...afterStop, runs: finished, active_windows: 0 });
  });
  assert.doesNotMatch(statusHtml(), /data-bench-active-banner|native window/);
  // Background cache update preserves BenchControls identity (no remount/flash).
  const controlsAfter = findNode(tree, (n) => n.type === BenchControls);
  assert.equal(controlsAfter.key, controlsBefore.key);

  // Backend top-level schedule_error is surfaced distinctly from per-schedule `error`,
  // and schedule actions are disabled while the scheduler is unavailable.
  await act(async () => {
    client.setQueryData(['bench', scope, 'index'], {
      ...afterStop,
      active_windows: 0,
      schedule_error: '专项循环配置无法读取，已停止定时测试',
    });
  });
  const scheduleErrorHtml = renderToStaticMarkup(wrap(tree));
  assert.match(scheduleErrorHtml, /data-bench-schedule-error-global="true"/);
  assert.match(scheduleErrorHtml, /Scheduler unavailable; future runs stopped/);
  assert.match(scheduleErrorHtml, /专项循环配置无法读取/);
  const rowWithDisabledSchedule = findRowNode(tree, 'acct-2', 'gpt-5');
  assert.ok(rowWithDisabledSchedule);
  assert.equal(rowWithDisabledSchedule.props.scheduleUnavailable, true);

  // Keepalive rows match the monitor's compact header: identity and controls share one row,
  // the active request is conveyed by the row tint, and a group schedule replaces per-target toggles.
  const keepaliveScope = { ...scope, keepalive: true };
  await act(async () => root.render(wrap(h(Shell, { keepalive: true }))));
  await act(async () => {
    await client.refetchQueries({ queryKey: ['bench', keepaliveScope] });
  });
  assert.ok(requests.some(([method, url]) => method === 'GET' && url.endsWith('/keepalive?library_revision=bank-v1')));
  assert.deepEqual(client.getQueryData(['bench', keepaliveScope, 'index']).library.tasks, keepaliveIndex.library.tasks);
  const keepaliveHtml = renderToStaticMarkup(wrap(tree));
  assert.doesNotMatch(keepaliveHtml, /data-testid="bench-(?:launch|schedule-toggle)"/);
  assert.doesNotMatch(keepaliveHtml, /data-bench-failure-reason=|data-testid="bench-delete-run-fail"|upstream 429 rate limited|earlier timeout/);
  assert.match(keepaliveHtml, /data-testid="bench-row-run-acct-2:gpt-5"/);
  const activeKeepaliveRow = keepaliveHtml.match(
    /<section[^>]*data-bench-target-row="true"[^>]*data-bench-channel-id="acct-1"[^>]*>[\s\S]*?<\/section>/
  )?.[0];
  const groupedKeepaliveRow = keepaliveHtml.match(
    /<section[^>]*data-bench-target-row="true"[^>]*data-bench-channel-id="acct-2"[^>]*>[\s\S]*?<\/section>/
  )?.[0];
  assert.ok(activeKeepaliveRow);
  assert.ok(groupedKeepaliveRow);
  assert.match(groupedKeepaliveRow, /data-bench-row-state="failed"/);
  assert.match(groupedKeepaliveRow, /data-bench-recent-strip="true"[^]*?>!<\/button>/);
  assert.match(activeKeepaliveRow, /data-bench-recent-strip="true"[^]*?>✓<\/button>/);
  await inspect('acct-2', 'run-fail');
  assert.match(statusHtml(), /data-bench-inspected-run="run-fail"[^]*?upstream 429 rate limited/);
  await inspect('acct-2', 'run-fail');
  assert.doesNotMatch(statusHtml(), /data-bench-failure-reason=|upstream 429 rate limited/);
  assert.match(keepaliveHtml, /Unified rotation/);
  assert.match(keepaliveHtml, /data-testid="bench-group-schedule-rotation"/);
  assert.match(keepaliveHtml, /data-bench-target-row="true"/);
  assert.match(activeKeepaliveRow, /data-bench-row-state="active"/);
  assert.match(activeKeepaliveRow, /论文<\/span>[^]*?研究问题与方法核查<\/span>[^]*?data-keepalive-level="easy"[^>]*>Easy</);
  assert.match(groupedKeepaliveRow, /交通系统<\/span>[^]*?data-keepalive-level="medium"[^>]*>Medium</);
  assert.doesNotMatch(groupedKeepaliveRow, /研究问题与方法核查/);
  assert.doesNotMatch(keepaliveHtml, /private-paper\\.pdf/);
  assert.match(activeKeepaliveRow, /before:bg-sky-500/);
  assert.doesNotMatch(activeKeepaliveRow, /data-bench-phase=/);
  assert.doesNotMatch(activeKeepaliveRow, /data-bench-schedule-id=/);
  assert.match(activeKeepaliveRow, /data-bench-schedule-summary="true"/);
  assert.match(activeKeepaliveRow, /data-testid="bench-row-schedule-toggle-acct-1:gpt-5"/);
  assert.doesNotMatch(groupedKeepaliveRow, /data-testid="bench-row-schedule-toggle-acct-2:gpt-5"/);
  const keepaliveRow = findRowNode(tree, 'acct-1', 'gpt-5');
  await act(async () => {
    keepaliveRow.props.onToggleTargetSchedule(false);
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  assert.ok(requests.some(([method, url]) => method === 'DELETE' && url === '/admin/axo/bench/keepalive/schedules/sched-1'));
  assert.equal(client.getQueryData(['bench', keepaliveScope, 'index']).schedules.length, 0);

  // BenchWorksPage mounts under a client root (Zustand SSR snapshot does not see client selection).
  await act(async () => {
    client.setQueryData(['me'], owner);
    useAuthStore.getState().auth.setAccessToken('tok');
    useAuthStore.getState().auth.setUser(owner);
  });
  const worksRouter = makeRouter('/bench-works');
  await worksRouter.load();
  let worksTree;
  function WorksShell() {
    const page = BenchWorksPage({});
    return h(WorksBody, { key: page.key, element: page });
  }
  function WorksBody({ element }) {
    worksTree = element.type(element.props);
    return null;
  }
  const wrapWorks = (node) =>
    h(rq.QueryClientProvider, { client }, h(I18nextProvider, { i18n }, h(RouterContextProvider, { router: worksRouter }, node)));
  worksRoot = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  await act(async () => worksRoot.render(wrapWorks(h(WorksShell))));
  const worksHtml = renderToStaticMarkup(wrapWorks(worksTree));
  assert.match(worksHtml, /AXO Works/);
  assert.match(worksHtml, /href="\/bench"/);
});

test('deleting a work clears its preview without erasing other projects or scores', async (t) => {
  const { readBenchScore, useDeleteRun, storageKey } = await vite.ssrLoadModule('/src/features/axo-bench/data.ts');
  const scope = { userId: 'owner', projectId: 'one' };
  const other = { ...scope, projectId: 'two' };
  const key = (s) => ['bench', s, 'index'];
  const client = new rq.QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: Infinity }, mutations: { gcTime: Infinity } },
  });
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  const id = 'latest-work';
  const score = `${storageKey(scope)}:score:${id}`;
  const sibling = `${storageKey(scope)}:score:first`;
  storage.setItem(score, '9/10');
  storage.setItem(sibling, '4');
  const index = {
    available: true,
    clients: { claude: true, codex: true },
    active_windows: 0,
    runs: [runs[5], runs[0]],
    schedules: [],
  };
  const preview = ['bench', scope, 'artifact', id];
  const cover = ['bench', scope, 'cover', id];
  client.setQueryData(preview, '<main>saved</main>');
  client.setQueryData(cover, new Blob(['png'], { type: 'image/png' }));
  for (const s of [scope, other]) client.setQueryData(key(s), index);
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    calls.push([url, options.method, options.headers['X-Project-ID']]);
    return calls.length === 1 ? Response.json({ error: 'conflict' }, { status: 409 }) : new Response(null, { status: 204 });
  });
  let remove, reply, scoreTree;
  function Probe() {
    remove = useDeleteRun(scope);
    scoreTree = Score({ scope, id, compact: true });
    return null;
  }
  t.after(async () => {
    await act(async () => root.unmount());
    client.clear();
    storage.clear();
  });
  await act(async () => root.render(h(rq.QueryClientProvider, { client }, h(I18nextProvider, { i18n }, h(Probe)))));
  assert.equal(scoreTree.props['data-bench-score'], 9);
  await act(async () => {
    await assert.rejects(remove.mutateAsync(id), /conflict/);
  });
  assert.deepEqual(client.getQueryData(key(scope)), index);
  assert.equal(client.getQueryData(preview), '<main>saved</main>');
  assert.equal(storage.getItem(score), '9/10');
  assert.equal(scoreTree.props['data-bench-score'], 9);
  const stale = client
    .fetchQuery({
      queryKey: key(scope),
      queryFn: () =>
        new Promise((resolve) => {
          reply = resolve;
        }),
    })
    .catch(() => {});
  await act(async () => {
    await remove.mutateAsync(id);
  });
  reply(index);
  await stale;
  assert.deepEqual(calls, Array(2).fill([`/admin/axo/bench/${id}`, 'DELETE', 'one']));
  assert.equal(client.getQueryData(preview), undefined);
  assert.equal(client.getQueryData(cover), undefined);
  assert.deepEqual(client.getQueryData(key(scope)), { ...index, runs: [runs[0]] });
  assert.deepEqual(client.getQueryData(key(other)), index);
  assert.equal(storage.getItem(score), null);
  assert.equal(scoreTree.props['data-bench-score'], 0);
  assert.equal(storage.getItem(sibling), '4');
  assert.equal(readBenchScore(scope, 'first'), 8);
});

test('useBenchCover fetches authenticated PNG thumbnail blobs and rejects non-image or error replies', async (t) => {
  const { useBenchCover } = await vite.ssrLoadModule('/src/features/axo-bench/data.ts');
  const scope = { userId: 'owner', projectId: 'project' };
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    calls.push([url, options.method, options.headers['X-Project-ID']]);
    if (url.endsWith('/ok-run/cover')) {
      return new Response(new Uint8Array([0x89, 0x50, 0x4e, 0x47]), {
        status: 200,
        headers: { 'Content-Type': 'image/png' },
      });
    }
    return Response.json({ error: 'unavailable' }, { status: 503 });
  });
  const client = new rq.QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  let okState, errState;
  function Probe() {
    okState = useBenchCover(scope, 'ok-run', true);
    errState = useBenchCover(scope, 'missing-cover', true);
    useBenchCover(scope, 'disabled-run', false);
    return null;
  }
  t.after(async () => {
    await act(async () => root.unmount());
    client.clear();
  });
  await act(async () => root.render(h(rq.QueryClientProvider, { client }, h(Probe))));
  assert.deepEqual(calls, [
    ['/admin/axo/bench/ok-run/cover', 'GET', 'project'],
    ['/admin/axo/bench/missing-cover/cover', 'GET', 'project'],
  ]);
  assert.ok(okState.data instanceof Blob);
  assert.equal(okState.data.type, 'image/png');
  assert.equal(errState.isError, true);
});
