import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { renderToStaticMarkup } from 'react-dom/server';
import { IsRestoringProvider, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createServer } from 'vite';

const storage = () => {
  const values = new Map();
  return {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, String(value)),
    removeItem: (key) => values.delete(key),
  };
};

test('sidebar preferences persist per account/instance without bypassing available navigation', async (t) => {
  const originals = new Map(['localStorage', 'sessionStorage', 'window', 'IS_REACT_ACT_ENVIRONMENT'].map((key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)]));
  const local = storage();
  const session = storage();
  session.setItem('axonhub_access_token', 'restored-session'); // /me can confirm the account before user info is persisted.
  Object.defineProperty(globalThis, 'localStorage', { value: local, configurable: true });
  Object.defineProperty(globalThis, 'sessionStorage', { value: session, configurable: true });
  const server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  let disconnect;
  try {
    const preferences = await server.ssrLoadModule('/src/stores/sidebarPreferences.ts');
    const { useAvailableSidebarData, useSidebarData } = await server.ssrLoadModule('/src/sidebar.ts');
    const { DisplayForm } = await server.ssrLoadModule('/src/features/settings/display/display-form.tsx');
    const { useAuthStore, clearCacheOnAuthChange } = await server.ssrLoadModule('/src/stores/authStore.ts');
    disconnect = clearCacheOnAuthChange(client);
    const events = Object.assign(new EventTarget(), { location: { origin: 'https://axo.example' } });
    Object.defineProperty(globalThis, 'window', { value: events, configurable: true });
    const { getSidebarPreferenceKey, saveSidebarHiddenRoutes, readSidebarHiddenRoutes, restoreSidebarDefaults, filterSidebarGroups } = preferences;
    const key = getSidebarPreferenceKey('https://axo.example', '/', 'owner');
    const available = [{ title: 'Admin', items: [{ title: 'Channels', url: '/channels' }, { title: 'System', url: '/system' }] }];
    const routes = (groups) => groups.flatMap((group) => group.items.flatMap((item) => item.items ?? [item]).map((item) => item.url));
    const owner = { id: 'owner', firstName: 'Owner', email: 'owner@example.com', isOwner: true, scopes: [], projects: [] };

    await t.test('all available routes including system settings can be hidden and restored', () => {
      assert.equal(saveSidebarHiddenRoutes(key, ['/channels', '/system', '/channels']), true);
      assert.deepEqual(readSidebarHiddenRoutes(key), ['/channels', '/system']);
      assert.deepEqual(routes(filterSidebarGroups(available, readSidebarHiddenRoutes(key))), []);
      assert.equal(saveSidebarHiddenRoutes(key, []), true);
      assert.deepEqual(routes(filterSidebarGroups(available, readSidebarHiddenRoutes(key))), ['/channels', '/system']);
      assert.equal(saveSidebarHiddenRoutes(key, ['/channels', '/system']), true);
      assert.equal(restoreSidebarDefaults(key), true);
      assert.equal(local.getItem(key), null);
      assert.deepEqual(readSidebarHiddenRoutes(key), []);
      assert.deepEqual(routes(filterSidebarGroups(available, readSidebarHiddenRoutes(key))), ['/channels', '/system']);
    });

    await t.test('account, origin and app base paths are isolated and anonymous users cannot save', () => {
      saveSidebarHiddenRoutes(key, ['/channels']);
      for (const other of [
        getSidebarPreferenceKey('https://axo.example', '/', 'other'),
        getSidebarPreferenceKey('https://other.example', '/', 'owner'),
        getSidebarPreferenceKey('https://axo.example', '/copy/', 'owner'),
      ]) {
        assert.notEqual(key, other);
        assert.deepEqual(readSidebarHiddenRoutes(other), []);
      }
      assert.equal(getSidebarPreferenceKey('https://axo.example', '/', undefined), null);
      assert.equal(saveSidebarHiddenRoutes(null, ['/channels']), false);
      assert.equal(restoreSidebarDefaults(null), false);
      assert.deepEqual(readSidebarHiddenRoutes(null), []);
    });

    await t.test('new pages default visible; unknown/disabled routes never become visible', () => {
      const groups = [{ title: 'Pages', items: [
        { title: 'New page', url: '/new-page' },
        { title: 'Disabled', url: '/disabled', isDisabled: true },
        { title: 'Submenu', items: [{ title: 'Allowed', url: '/allowed' }, { title: 'Denied', url: '/denied', isDisabled: true }] },
      ] }];
      assert.deepEqual(routes(filterSidebarGroups(groups, ['/unknown', '/channels'])), ['/new-page', '/allowed']);
      assert.deepEqual(routes(filterSidebarGroups(groups, [])), ['/new-page', '/allowed']);
      assert.deepEqual(filterSidebarGroups(groups, ['/new-page', '/allowed']), []);
    });

    await t.test('malformed storage falls back to defaults; unavailable storage reports failure', () => {
      for (const value of ['{', '{}', 'null']) {
        local.setItem(key, value);
        assert.deepEqual(readSidebarHiddenRoutes(key), []);
      }
      local.setItem(key, JSON.stringify([null, 42, 'Channels', '/channels', '/system']));
      assert.deepEqual(readSidebarHiddenRoutes(key), ['/channels', '/system']);
      Object.defineProperty(globalThis, 'localStorage', { configurable: true, get() { throw new Error('storage blocked'); } });
      try {
        assert.deepEqual(readSidebarHiddenRoutes(key), []);
        assert.equal(saveSidebarHiddenRoutes(key, ['/channels']), false);
        assert.equal(restoreSidebarDefaults(key), false);
      } finally {
        Object.defineProperty(globalThis, 'localStorage', { value: local, configurable: true });
      }
    });

    await t.test('sidebar data consumer applies saved visibility after permission and capability filtering', () => {
      const form = () => renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(DisplayForm)));
      assert.match(form().match(/<button\b[^>]*data-testid="sidebar-display-reset"[^>]*>/)?.[0] ?? '', /\sdisabled(?:=""|\s|>)/);
      client.setQueryData(['me'], owner);
      let groups;
      let availableGroups;
      function SidebarNavigation() {
        groups = useSidebarData().navGroups;
        availableGroups = useAvailableSidebarData().navGroups;
        return null;
      }
      const render = () => {
        renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(SidebarNavigation)));
        return groups;
      };
      for (const capabilities of [undefined, {}, { monitor: false }, { monitor: 'true' }]) {
        client.setQueryData(['systemStatus'], { isInitialized: true, capabilities });
        restoreSidebarDefaults(key);
        assert.equal(routes(render()).includes('/monitor'), false);
      }
      client.setQueryData(['systemStatus'], { isInitialized: true, capabilities: { monitor: true } });
      assert.equal(routes(render()).includes('/monitor'), true);
      const icons = new Map(groups.flatMap((group) => group.items.map((item) => [item.url, item.icon])));
      for (const [left, right] of [['/egress', '/prompt-protection-rules'], ['/models', '/project/playground']]) {
        assert.ok(icons.get(left) && icons.get(right));
        assert.notEqual(icons.get(left), icons.get(right));
      }
      saveSidebarHiddenRoutes(key, ['/monitor']);
      assert.equal(routes(render()).includes('/monitor'), false);
      assert.match(form().match(/<button\b[^>]*data-sidebar-route="\/monitor"[^>]*>/)?.[0] ?? '', /aria-checked="false"/);
      const savedForm = form();
      const reset = savedForm.match(/<button\b[^>]*data-testid="sidebar-display-reset"[^>]*>/)?.[0];
      assert.ok(reset && !/\sdisabled(?:=""|\s|>)/.test(reset), 'saved hidden pages can be restored without first editing another page');
      restoreSidebarDefaults(key);
      assert.equal(routes(render()).includes('/monitor'), true);
      client.setQueryData(['me'], { ...owner, isOwner: false, scopes: ['read_channels'] });
      assert.equal(routes(render()).includes('/proxy-presets'), false);
      client.setQueryData(['me'], { ...owner, isOwner: false, scopes: ['read_settings'] });
      assert.equal(routes(render()).includes('/system'), true);
      assert.equal(routes(render()).includes('/proxy-presets'), true, 'proxy presets keep the settings read permission they had as a system tab');
      assert.equal(routes(render()).includes('/channels'), false);
      assert.equal(routes(render()).includes('/monitor'), false);
      saveSidebarHiddenRoutes(key, ['/system']);
      assert.equal(routes(render()).includes('/system'), false);
      assert.equal(routes(availableGroups).includes('/system'), true);
      restoreSidebarDefaults(key);
      assert.equal(routes(render()).includes('/system'), true);
    });

    await t.test('a session switch drops fresh owner proof and uses only the new account’s preferences', async () => {
      const document = new EventTarget();
      document.defaultView = Object.assign(events, { document, HTMLIFrameElement: class {} });
      Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', { configurable: true, value: true });
      const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
      let prefs, availableRoutes;
      function Probe() {
        const { userId, navGroups } = useAvailableSidebarData();
        prefs = preferences.useSidebarPreferences(userId);
        availableRoutes = routes(navGroups);
        return null;
      }
      // Pause fetching so the pending /me interval of the second login is observable without network or timers.
      const render = () => act(async () => root.render(createElement(QueryClientProvider, { client },
        createElement(IsRestoringProvider, { value: true }, createElement(Probe)))));
      const auth = useAuthStore.getState().auth;
      const status = { isInitialized: true, capabilities: { monitor: true } };
      try {
        client.setQueryData(['me'], owner);
        client.setQueryData(['systemStatus'], status);
        saveSidebarHiddenRoutes(key, ['/channels']);
        await render();
        assert.ok(availableRoutes.includes('/monitor'));
        const saved = prefs.hiddenRoutes;
        assert.deepEqual(saved, ['/channels']);
        await render();
        assert.strictEqual(prefs.hiddenRoutes, saved, 'an unrelated render must not reset the editor draft');

        await act(async () => auth.setAccessToken('next-session', false));
        assert.equal(client.getQueryData(['me']), undefined);
        assert.equal(useAuthStore.getState().auth.user, null);
        assert.equal(prefs.canPersist, false, 'a token alone does not identify the account');
        const reader = { ...owner, id: 'reader', isOwner: false, scopes: ['read_settings'] };
        await act(async () => { client.setQueryData(['systemStatus'], status); auth.setUser(reader); });
        assert.ok(availableRoutes.includes('/system') && !availableRoutes.includes('/channels') && !availableRoutes.includes('/monitor'));
        assert.equal(prefs.scopeKey, getSidebarPreferenceKey(events.location.origin, '/', reader.id));
        assert.deepEqual(prefs.hiddenRoutes, []);
        client.setQueryData(['me'], reader);
        await act(async () => auth.reset());
        assert.equal(client.getQueryData(['me']), undefined);
        assert.equal(prefs.saveHiddenRoutes(['/system']), false);
        assert.deepEqual(readSidebarHiddenRoutes(key), ['/channels']);
      } finally {
        await act(async () => root.unmount());
      }
    });
  } finally {
    disconnect?.();
    client.clear();
    await server.close();
    for (const [key, descriptor] of originals) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete globalThis[key];
    }
  }
});
