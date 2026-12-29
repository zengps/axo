import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { createServer } from 'vite';

const storage = () => {
  const values = new Map();
  return {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, String(value)),
    removeItem: (key) => values.delete(key),
    clear: () => values.clear(),
  };
};

test('remembered sign-ins survive new tabs; temporary sign-ins and sign-out leave no persistent session', async () => {
  const originals = new Map(['localStorage', 'sessionStorage'].map((key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)]));
  const local = storage();
  const session = storage();
  Object.defineProperty(globalThis, 'localStorage', { value: local, configurable: true });
  Object.defineProperty(globalThis, 'sessionStorage', { value: session, configurable: true });
  const server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../', import.meta.url)),
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  const tokenKey = 'axonhub_access_token';
  const userKey = 'axonhub_user_info';
  const user = { id: 'owner', email: 'local-owner', isOwner: true };
  const reload = async () => {
    server.moduleGraph.invalidateAll();
    return (await server.ssrLoadModule('/src/stores/authStore.ts')).useAuthStore;
  };
  try {
    // Keep existing users signed in after upgrading from localStorage-only auth.
    local.setItem(tokenKey, 'legacy-token');
    local.setItem(userKey, JSON.stringify(user));
    let store = await reload();
    assert.equal(store.getState().auth.accessToken, 'legacy-token');
    assert.deepEqual(store.getState().auth.user, user);

    store.getState().auth.setAccessToken('tab-token', false);
    store.getState().auth.setUser(user);
    assert.equal(local.getItem(tokenKey), null);
    assert.equal(local.getItem(userKey), null);
    assert.equal(session.getItem(tokenKey), 'tab-token');
    assert.deepEqual(JSON.parse(session.getItem(userKey)), user);
    store = await reload();
    assert.equal(store.getState().auth.accessToken, 'tab-token');
    assert.deepEqual(store.getState().auth.user, user);
    session.clear(); // A fresh tab/browser session must not inherit an unchecked sign-in.
    store = await reload();
    assert.equal(store.getState().auth.accessToken, '');
    assert.equal(store.getState().auth.user, null);

    store.getState().auth.setAccessToken('remembered-token', true);
    store.getState().auth.setUser(user);
    assert.equal(local.getItem(tokenKey), 'remembered-token');
    assert.equal(session.getItem(tokenKey), null);
    session.clear();
    store = await reload();
    assert.equal(store.getState().auth.accessToken, 'remembered-token');
    assert.deepEqual(store.getState().auth.user, user);

    // Signing in again without remember must remove both the old token and old identity.
    store.getState().auth.setAccessToken('next-tab-token', false);
    assert.equal(local.getItem(tokenKey), null);
    assert.equal(local.getItem(userKey), null);
    assert.equal(session.getItem(userKey), null);
    store.getState().auth.setUser(user);
    store.getState().auth.reset();
    for (const target of [local, session]) {
      assert.equal(target.getItem(tokenKey), null);
      assert.equal(target.getItem(userKey), null);
    }
    store = await reload();
    assert.equal(store.getState().auth.accessToken, '');
    assert.equal(store.getState().auth.user, null);
  } finally {
    await server.close();
    for (const [key, descriptor] of originals) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete globalThis[key];
    }
  }
});
