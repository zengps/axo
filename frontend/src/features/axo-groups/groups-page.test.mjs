import { createServer } from 'vite';
import { Children, act, createElement as h, isValidElement } from 'react';
import { createRoot } from 'react-dom/client';
import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider } from 'react-i18next';

const base = '/admin/axo/groups',
  project = 'gid://axonhub/Project/42';
const globals = Object.getOwnPropertyDescriptors(globalThis);
const document = new EventTarget();
const window = Object.assign(new EventTarget(), { document, HTMLIFrameElement: class {} });
document.defaultView = window;
const setGlobal = (key, value) => Object.defineProperty(globalThis, key, { configurable: true, value });
const restore = (key) => (globals[key] ? Object.defineProperty(globalThis, key, globals[key]) : delete globalThis[key]);
let vite, Page, Card, projects, i18n, rq;
before(async () => {
  // React Query chooses its scheduler at import time. Exercise real browser
  // polling/staleness with a virtual clock, without starting an app or browser.
  setGlobal('window', window);
  try {
    rq = await import('@tanstack/react-query');
  } finally {
    restore('window');
  }
  vite = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    appType: 'custom',
  });
  ({ default: Page } = await vite.ssrLoadModule('/src/features/axo-groups/index.tsx'));
  ({ GroupCard: Card } = await vite.ssrLoadModule('/src/features/axo-groups/components/group-card.tsx'));
  ({ useProjectStore: projects } = await vite.ssrLoadModule('/src/stores/projectStore.ts'));
  ({ default: i18n } = await vite.ssrLoadModule('/src/lib/i18n.ts'));
  await i18n.changeLanguage('en');
  setGlobal('window', window);
  setGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  rq.notifyManager.setScheduler(queueMicrotask);
});
after(async () => {
  rq?.notifyManager.setScheduler(rq.defaultScheduler);
  restore('window');
  restore('IS_REACT_ACT_ENVIRONMENT');
  await vite?.close();
});

const index = {
  captured_at: '2026-12-01T12:00:00Z',
  system_policy: { strategy: 'failover', sticky: 'disabled' },
  api_paths: [{ id: 'anthropic_messages', label: 'Messages', path: '/v1/messages' }],
  api_keys: [{ id: 8, name: 'Key Eight' }],
  groups: ['alpha', 'beta'].map((name, i) => ({
    name,
    channel_count: 1,
    enabled_count: 1,
    kinds: ['mapping'],
    members: [
      {
        channel_id: i + 1,
        channel_name: `configured-${name}`,
        enabled: true,
        status: 'enabled',
        actual_models: [name],
        sources: ['mapping'],
        configured_order: 1,
        association_priority: null,
        ordering_weight: 99 - i,
      },
    ],
  })),
};
function ranking(name, label, strategy = 'failover') {
  const member = index.groups.find((g) => g.name === name).members[0];
  return {
    captured_at: index.captured_at,
    inbound_model: name,
    mapped_model: name,
    effective_policy: { strategy, sticky: 'disabled' },
    api_path: '/v1/messages',
    ranking_kind: 'partial',
    unresolved_conditions: [],
    top_k: 1,
    members: [
      {
        ...member,
        channel_name: label,
        eligible: true,
        rank_min: 1,
        rank_max: 1,
        score_parts: [{ id: 'group-failover', value: 0 }],
        top_k_status: 'within',
      },
    ],
  };
}
function find(node, predicate) {
  if (!isValidElement(node)) return;
  if (predicate(node)) return node;
  for (const child of Children.toArray(node.props.children)) {
    const found = find(child, predicate);
    if (found) return found;
  }
}

// Mount the real keyed page and its real stores/hooks. Inspect its leaf controls
// like the channel-list interaction tests; render their complete markup for UI assertions.
async function fixture(t) {
  const calls = [],
    errors = [];
  const client = new rq.QueryClient({
    queryCache: new rq.QueryCache({ onError: (e) => errors.push(e) }),
    defaultOptions: { queries: { retry: false, gcTime: Infinity } },
  });
  client.setQueryData(['me'], { id: 'owner', isOwner: true, scopes: ['*'], projects: [] });
  projects.getState().setSelectedProjectId(project);
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'], now: Date.now() });
  t.mock.method(
    globalThis,
    'fetch',
    (url, { headers, signal, method, body }) =>
      new Promise((resolve) => {
        const kind = url === base ? 'index' : url === `${base}/preview` ? 'preview' : url.startsWith(`${base}/recent?`) ? 'recent' : null;
        assert.ok(kind, `unexpected request: ${url}`);
        assert.equal(method, kind === 'preview' ? 'POST' : 'GET');
        calls.push({
          kind,
          project: headers['X-Project-ID'],
          body: body && JSON.parse(body),
          url,
          signal,
          reply: (data, status = 200) => resolve(Response.json(data, { status })),
        });
      })
  );
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  let tree,
    mountId = 0;
  function Entry() {
    const element = Page();
    return h(Body, { key: element.key, element });
  }
  function Body({ element }) {
    tree = element.type(element.props);
    return null;
  }
  const wrap = (node) => h(rq.QueryClientProvider, { client }, h(I18nextProvider, { i18n }, node));
  const render = () => act(async () => root.render(wrap(h(Entry, { key: ++mountId }))));
  const element = (predicate) => find(tree, predicate);
  const read = (kind) => calls.filter((c) => c.kind === kind);
  t.after(async () => {
    await act(async () => root.unmount());
    client.clear();
    for (const call of calls) call.reply({});
  });
  await render();
  assert.deepEqual(
    calls.map((c) => c.kind),
    ['index']
  );
  return {
    calls,
    errors,
    client,
    read,
    render,
    html: () => renderToStaticMarkup(wrap(tree)),
    card: () => element((n) => n.type === Card)?.props,
    refresh: () => act(async () => element((n) => n.props.onClick && 'aria-busy' in n.props).props.onClick()),
    input: (id, value) => act(async () => element((n) => n.props.id === `axo-group-${id}`).props.onChange({ target: { value } })),
    select: (id, value) =>
      act(async () =>
        element((n) => n.props.onValueChange && find(n, (child) => child.props.id === `axo-group-${id}`)).props.onValueChange(value)
      ),
    reply: (kind, data, status) => act(async () => read(kind).at(-1).reply(data, status)),
    tick: (ms) =>
      act(async () => {
        t.mock.timers.tick(ms);
      }),
  };
}

test('cold load, overlapping manual refresh and polls share reads; slow or failed rankings recover without blanking the page', async (t) => {
  const f = await fixture(t);
  await f.refresh();
  assert.equal(f.calls.length, 1);
  await f.reply('index', index);
  assert.deepEqual(f.calls.map((c) => c.kind).sort(), ['index', 'preview', 'recent']);
  assert.match(f.html(), /Base position 1 · Configured weight 99/);
  const coldPreview = f.read('preview')[0];
  await f.refresh();
  await f.refresh();
  assert.deepEqual(
    ['index', 'preview', 'recent'].map((k) => f.read(k).length),
    [2, 1, 1]
  );
  assert.equal(coldPreview.signal.aborted, false);
  await f.reply('index', index);
  await f.reply('recent', { requests: [] });
  await f.reply('preview', ranking('alpha', 'first-ranking'));
  assert.match(f.html(), /Live rank 1/);
  // A fast revisit reuses all three current snapshots; no unconditional read on mount.
  const count = f.calls.length;
  await f.render();
  assert.equal(f.calls.length, count);
  assert.match(f.html(), /first-ranking/);
  await f.tick(2_001);
  assert.deepEqual(
    ['index', 'preview', 'recent'].map((k) => f.read(k).length),
    [2, 2, 1]
  );
  await f.tick(3_000);
  assert.deepEqual(
    ['index', 'preview', 'recent'].map((k) => f.read(k).length),
    [2, 2, 2]
  );
  assert.match(f.html(), /first-ranking/, 'normal polling does not flash to an empty or static view');
  const busy = f.read('preview').at(-1);
  await f.refresh();
  await f.refresh();
  assert.deepEqual(
    ['index', 'preview', 'recent'].map((k) => f.read(k).length),
    [3, 2, 2]
  );
  assert.equal(busy.signal.aborted, false, 'a user click must not cancel a poll with cached data');
  await f.tick(5_010);
  assert.match(f.html(), /configured-alpha/);
  assert.doesNotMatch(f.html(), /first-ranking|data-testid="axo-group-live-rank"/, 'do not keep an expired rank during a stuck read');
  await f.reply('index', index);
  await f.reply('recent', { requests: [] });
  await f.reply('preview', { error: 'preview database busy' }, 503);
  assert.match(f.html(), /Retrying automatically/);
  assert.doesNotMatch(f.html(), /role="alert"|first-ranking/);
  await f.tick(5_001);
  assert.equal(f.read('preview').length, 3, 'a transient error retries without interaction');
  await f.reply('preview', ranking('alpha', 'recovered-ranking'));
  assert.match(f.html(), /recovered-ranking/);
  assert.doesNotMatch(f.html(), /axo-group-base-order|Retrying automatically/);
});

test('current group, text filters, key, strategy, session and project scope never inherit late or foreign rankings', async (t) => {
  const f = await fixture(t);
  await f.reply('index', index);
  await f.reply('recent', { requests: [] });
  await f.reply('preview', ranking('alpha', 'prior-result'));
  const counts = () => ['index', 'preview', 'recent'].map((k) => f.read(k).length);
  await f.select('api-key', '8');
  const oldKey = f.read('preview').at(-1);
  assert.equal(oldKey.body.api_key_id, 8);
  assert.equal(f.card().preview, undefined);
  await f.select('strategy', 'round-robin');
  const oldGroup = f.read('preview').at(-1);
  assert.equal(oldGroup.body.strategy, 'round-robin');
  assert.ok(oldKey.signal.aborted);
  await f.input('search', 'beta');
  assert.equal(f.card().group.name, 'beta');
  assert.match(f.html(), /configured-beta/);
  assert.doesNotMatch(f.html(), /configured-alpha|prior-result/);
  assert.ok(oldGroup.signal.aborted);
  assert.deepEqual(counts(), [1, 4, 2]);
  const betaHistory = {
    request_id: 71,
    created_at: index.captured_at,
    api_key_id: 8,
    api_key_name: 'Key Eight',
    trace_id: 'trace-71',
    thread_id: null,
    stream: true,
    api_path: 'anthropic_messages',
    status: 'completed',
    executions: [],
  };
  await f.reply('recent', { requests: [betaHistory] });
  await f.reply('preview', ranking('beta', 'current-beta', 'round-robin'));
  await act(async () => {
    oldKey.reply({ error: 'obsolete read' }, 503);
    oldGroup.reply(ranking('alpha', 'wrong-group'));
  });
  assert.match(f.html(), /current-beta/);
  assert.doesNotMatch(f.html(), /obsolete read|wrong-group/);
  assert.deepEqual(f.errors, [], 'canceled reads produce neither page errors nor global query errors');
  await act(async () => f.card().recent.props.onSelect(betaHistory));
  await f.tick(251);
  const session = f.read('preview').at(-1);
  assert.deepEqual(session.body, {
    inbound_model: 'beta',
    api_key_id: 8,
    api_path: 'anthropic_messages',
    stream: true,
    trace_id: 'trace-71',
  });
  await f.input('prompt-tokens', '-1');
  assert.match(f.html(), /Enter a nonnegative whole number/);
  assert.ok(session.signal.aborted);
  const before = f.calls.length;
  await f.input('prompt-tokens', '2');
  await f.input('prompt-tokens', '20');
  await f.tick(200);
  assert.equal(f.calls.length, before);
  assert.equal(f.card().preview, undefined);
  await f.tick(51);
  assert.equal(f.calls.length, before + 1);
  assert.equal(f.read('preview').at(-1).body.prompt_tokens, 20);
  assert.equal(f.card().recent.props.selectedRequestId, undefined);
  const departing = f.read('preview').at(-1);
  await act(async () => projects.getState().setSelectedProjectId('other-project'));
  assert.equal(f.card(), undefined);
  assert.ok(departing.signal.aborted);
  assert.equal(f.read('index').at(-1).project, 'other-project');
  await f.reply('index', index);
  const next = f.read('preview').at(-1);
  assert.equal(next.project, 'other-project');
  assert.deepEqual(next.body, { inbound_model: 'alpha', api_path: 'anthropic_messages', stream: false });
  await act(async () => departing.reply(ranking('beta', 'foreign-project')));
  assert.doesNotMatch(f.html(), /current-beta|foreign-project|trace-71/);
});

test('cold index errors, retained configuration, bad parameters and a shared owner denial have distinct recovery paths', async (t) => {
  const f = await fixture(t);
  await f.reply('index', { error: 'config unavailable' }, 503);
  assert.match(f.html(), /Could not load groups/);
  assert.match(f.html(), /HTTP 503: config unavailable/);
  assert.equal(f.card(), undefined);
  assert.doesNotMatch(f.html(), /Configured members|No configured inbound groups/);
  await f.refresh();
  await f.reply('index', index);
  await f.reply('recent', { requests: [] });
  await f.reply('preview', ranking('alpha', 'old-score'));
  await f.refresh();
  await f.reply('index', { error: 'snapshot busy' }, 503);
  await f.reply('recent', { requests: [] });
  await f.reply('preview', { error: 'key outside project' }, 400);
  const staleConfig = f.html();
  assert.match(staleConfig, /Showing the last configuration read/);
  assert.match(staleConfig, /HTTP 400: key outside project/);
  assert.match(staleConfig, /Base position 1/);
  assert.doesNotMatch(staleConfig, /old-score|Retrying automatically/);
  const before = f.read('preview').length;
  await f.tick(15_000);
  assert.equal(f.read('preview').length, before, 'do not repeatedly poll unchanged invalid input');
  await act(async () => f.card().onRetryPreview());
  assert.equal(f.read('preview').length, before + 1);
  await f.reply('preview', { error: 'owner required' }, 403);
  assert.match(f.html(), /Group access denied/);
  assert.match(f.html(), /HTTP 403: owner required/);
  assert.doesNotMatch(f.html(), /configured-alpha|old-score|Preview context|Base position 1/);
  await f.refresh();
  assert.equal(f.card(), undefined, 'retrying a denial cannot flash cached owner data');
  await f.reply('index', index);
  await f.reply('recent', { requests: [] });
  await f.reply('preview', ranking('alpha', 'authorized'));
  assert.match(f.html(), /authorized/);
  await f.refresh();
  await f.reply('index', { error: 'expired session' }, 401);
  assert.match(f.html(), /HTTP 401: expired session/);
  assert.equal(f.card(), undefined);
  assert.doesNotMatch(f.html(), /authorized|configured-alpha|Preview context/);
});

test('configuration revalidation that changes the system strategy cannot reuse an otherwise identical live preview', async (t) => {
  const f = await fixture(t);
  await f.reply('index', index);
  await f.reply('recent', { requests: [] });
  await f.reply('preview', ranking('alpha', 'previous-failover'));
  await f.refresh();
  const previous = f.read('preview').at(-1);
  const nextIndex = { ...index, system_policy: { strategy: 'round-robin', sticky: 'disabled' } };
  await f.reply('index', nextIndex);
  assert.ok(previous.signal.aborted);
  assert.match(f.html(), /System default strategy: round robin/);
  assert.doesNotMatch(f.html(), /previous-failover|data-testid="axo-group-live-rank"/);
  assert.deepEqual(f.read('preview').at(-1).body, previous.body, 'both leave the effective strategy to the server');
  await f.reply('preview', ranking('alpha', 'native-round-robin', 'round-robin'));
  await act(async () => previous.reply(ranking('alpha', 'late-failover')));
  assert.match(f.html(), /native-round-robin/);
  assert.doesNotMatch(f.html(), /late-failover/);
  assert.deepEqual(f.errors, []);
});
