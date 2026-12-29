import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { onlineManager } from '@tanstack/react-query';
import { createServer } from 'vite';

let server, ProxyGeoCache, proxyGeoCache, ProxyLocation, i18n, authStore;
const session = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage');
const owner = { id: 'geo-owner', isOwner: true };
const flush = () => new Promise((resolve) => setImmediate(resolve));
const storage = () => {
  let value = null;
  return { getItem: () => value, setItem: (_key, next) => { value = next; } };
};
const display = (ip) => ({ state: 'available', ip, regionCode: 'JP', checkedAt: new Date().toISOString(), latencyMs: 90, stale: false, checking: false });

before(async () => {
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: { getItem: (key) => key === 'axonhub_user_info' ? JSON.stringify(owner) : 'fixture-token' } });
  server = await createServer({ configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } }, esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] }, server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom' });
  ({ ProxyGeoCache, proxyGeoCache } = await server.ssrLoadModule('/src/features/system/data/proxy-geo-cache.ts'));
  ({ ProxyLocation } = await server.ssrLoadModule('/src/features/system/components/proxy-location.tsx'));
  ({ useAuthStore: authStore } = await server.ssrLoadModule('/src/stores/authStore.ts'));
  i18n = createInstance();
  await i18n.init({ lng: 'en', keySeparator: false, resources: { en: { translation: JSON.parse(readFileSync(new URL('../../../locales/en/system.json', import.meta.url), 'utf8')) } } });
});
after(async () => {
  await server?.close();
  if (session) Object.defineProperty(globalThis, 'sessionStorage', session);
  else delete globalThis.sessionStorage;
});
const render = (sample) => renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(ProxyLocation, { display: sample, showStatus: true })));

function watch(t, cache, ip, allowed = () => true) {
  let notify;
  const settled = new Promise((resolve) => { notify = resolve; });
  const stop = cache.subscribe(ip, notify, allowed);
  t.after(stop);
  return { settled, stop };
}

test('GeoJS preserves zero-valued string coordinates and accuracy, omits credentials, and enriches the measured IP', async (t) => {
  const ip = '2001:db8::8';
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    assert.equal(url, 'https://get.geojs.io/v1/ip/geo/2001%3Adb8%3A%3A8.json');
    assert.equal(options.credentials, 'omit');
    assert.equal(options.referrerPolicy, 'no-referrer');
    assert.equal(options.redirect, 'error');
    assert.equal(options.headers, undefined);
    assert.equal(options.body, undefined);
    assert.ok(options.signal instanceof AbortSignal);
    return Response.json({ ip, country: 'Japan', country_code: 'JP', region: 'Tokyo', city: 'Tokyo', organization: 'Example ISP',
      timezone: 'Asia/Tokyo', latitude: '0', longitude: '0.0', accuracy: 20 });
  });
  await watch(t, proxyGeoCache, ip).settled;
  assert.deepEqual(proxyGeoCache.get(ip), { country_code: 'JP', country: 'Japan', region: 'Tokyo', city: 'Tokyo', isp: 'Example ISP',
    timezone: 'Asia/Tokyo', latitude: 0, longitude: 0, accuracy_radius: 20, source: 'GeoJS' });
  const html = render(display(ip));
  assert.match(html, /Japan \(JP\).*Tokyo/);
  assert.match(html, /fi-jp/);
  assert.match(html, /ip-lookup\?query=2001%3Adb8%3A%3A8/);
  for (const state of ['unchecked', 'unavailable', 'stale', 'unknown']) {
    assert.doesNotMatch(render({ ...display(ip), state }), /Tokyo|iplocation|fi-jp/);
  }
  onlineManager.setOnline(false);
  try {
    assert.doesNotMatch(render(display(ip)), /Tokyo/);
  } finally { onlineManager.setOnline(true); }
  const initial = authStore.getInitialState();
  const previous = initial.auth;
  initial.auth = { ...previous, user: { ...owner, isOwner: false } };
  try { assert.doesNotMatch(render(display(ip)), /Tokyo/); }
  finally { initial.auth = previous; }
});

test('wrong-IP, HTTP denials and deadline failures never replace CF country or IP or retry immediately', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: Date.now() });
  for (const [index, failure] of ['wrong-ip', 403, 429, 'timeout'].entries()) {
    const ip = `198.51.100.${40 + index}`;
    let calls = 0;
    t.mock.method(globalThis, 'fetch', async (_url, options) => {
      calls++;
      if (failure === 'timeout') return new Promise((_resolve, reject) => options.signal.addEventListener('abort', () => reject(new Error('timeout')), { once: true }));
      return Response.json({ ip: '203.0.113.99', country_code: 'US', city: 'Wrong city' }, { status: typeof failure === 'number' ? failure : 200 });
    });
    const request = watch(t, proxyGeoCache, ip);
    if (failure === 'timeout') {
      // A prior service denial pauses the whole queue for five minutes.
      t.mock.timers.tick(5 * 60_000);
      await flush();
      t.mock.timers.tick(4000);
    } else if (failure === 429) {
      t.mock.timers.tick(5 * 60_000);
    }
    await request.settled;
    request.stop();
    assert.equal(proxyGeoCache.get(ip), undefined);
    const html = render(display(ip));
    assert.match(html, /Japan \(JP\)/);
    assert.ok(html.includes(ip));
    assert.doesNotMatch(html, /Wrong city|United States/);
    const duplicate = watch(t, proxyGeoCache, ip);
    await flush();
    assert.equal(calls, 1);
    duplicate.stop();
  }
});

test('duplicate IPs share a serial queue, eligibility is checked before dispatch, and unmount aborts', async (t) => {
  const cache = new ProxyGeoCache(() => undefined);
  const replies = [];
  const calls = [];
  let active = 0, peak = 0;
  t.mock.method(globalThis, 'fetch', (url, options) => new Promise((resolve, reject) => {
    const ip = decodeURIComponent(url.split('/').pop().replace('.json', ''));
    calls.push(ip); active++; peak = Math.max(peak, active);
    replies.push(() => { active--; resolve(Response.json({ ip, country_code: 'JP' })); });
    options.signal.addEventListener('abort', () => { active--; reject(new Error('unmounted')); }, { once: true });
  }));
  const first = watch(t, cache, '198.51.100.1');
  const duplicate = watch(t, cache, '198.51.100.1');
  const second = watch(t, cache, '198.51.100.2');
  let permitted = true;
  const cancelled = watch(t, cache, '198.51.100.3', () => permitted);
  permitted = false;
  assert.deepEqual(calls, ['198.51.100.1']);
  replies.shift()();
  await first.settled;
  await duplicate.settled;
  replies.shift()();
  await second.settled;
  assert.deepEqual(calls, ['198.51.100.1', '198.51.100.2']);
  assert.equal(peak, 1);
  cancelled.stop();
  const abandoned = watch(t, cache, '198.51.100.4');
  abandoned.stop();
  await flush();
  assert.equal(active, 0);
  assert.equal(cache.get('198.51.100.4'), undefined);
});

test('browser cache survives page changes, expires after 24 hours, and retains at most 128 recent IPs', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: Date.now() });
  const persisted = storage();
  const cache = new ProxyGeoCache(() => persisted);
  let calls = 0;
  t.mock.method(globalThis, 'fetch', async (url) => {
    calls++;
    const ip = decodeURIComponent(url.split('/').pop().replace('.json', ''));
    return Response.json({ ip, country_code: 'JP', latitude: '0', longitude: '0', accuracy: 0 });
  });
  for (let i = 1; i <= 129; i++) {
    const request = watch(t, cache, `198.51.100.${i}`);
    await request.settled;
    request.stop();
  }
  assert.equal(JSON.parse(persisted.getItem()).length, 128);
  assert.equal(cache.get('198.51.100.1'), undefined);
  const nextPage = new ProxyGeoCache(() => persisted);
  const remembered = watch(t, nextPage, '198.51.100.129');
  await flush();
  assert.equal(calls, 129);
  assert.equal(nextPage.get('198.51.100.129').accuracy_radius, 0);
  remembered.stop();
  t.mock.timers.tick(24 * 60 * 60_000 + 1);
  assert.equal(nextPage.get('198.51.100.129'), undefined);
  const fresh = watch(t, nextPage, '198.51.100.129');
  await fresh.settled;
  fresh.stop();
  assert.equal(calls, 130);
});
