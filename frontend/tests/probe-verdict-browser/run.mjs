// Standalone offline component regression: node tests/probe-verdict-browser/run.mjs
import assert from 'node:assert/strict';
import { performance } from 'node:perf_hooks';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { build } from 'vite';
import tailwindcss from '@tailwindcss/vite';
import { chromium, expect as playwrightExpect } from '@playwright/test';
import { channelID, health, keyResults, keys, maskKey, model, reason, timestamp } from './data.mjs';

const expect = playwrightExpect.configure({ timeout: 2500 });
const started = performance.now();
const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, '../..');
const origin = 'http://probe-fixture.invalid';
const expectedOperations = [
  { method: 'GET', pathname: '/admin/axo/monitor/channel-health', response: health },
  {
    method: 'POST', pathname: '/admin/graphql', operation: 'GetChannelDisabledAPIKeys', variables: { id: channelID },
    response: { data: { node: { id: channelID, disabledAPIKeys: [{ key: keys[4], disabledAt: new Date(timestamp).toISOString(), errorCode: 403, reason: '合成停用标记', expiresAt: null }] } } },
  },
  ...keys.slice(0, 4).map((key, index) => ({
    method: 'POST', pathname: '/admin/graphql', operation: 'TestChannelAPIKey', variables: { channelID, key, modelID: model },
    response: { data: { testChannelAPIKey: keyResults[index] } },
  })),
];

// No repository Vite config, dev server, application entrypoint, disk bundle or env files.
const bundle = await build({
  root, configFile: false, envDir: false, publicDir: false, logLevel: 'error',
  plugins: [tailwindcss()],
  resolve: { alias: { '@': path.join(root, 'src') } },
  define: { 'process.env.NODE_ENV': JSON.stringify('production') },
  esbuild: { jsx: 'automatic' },
  css: { postcss: {} },
  build: {
    write: false, target: 'esnext', minify: false, cssMinify: false,
    lib: { entry: path.join(here, 'fixture.tsx'), formats: ['es'], fileName: 'fixture' },
    rollupOptions: { output: { inlineDynamicImports: true } },
  },
});
const outputs = (Array.isArray(bundle) ? bundle : [bundle]).flatMap((item) => item.output);
const script = outputs.find((item) => item.type === 'chunk');
const css = outputs.find((item) => item.type === 'asset' && item.fileName.endsWith('.css'));
assert.ok(script && css, 'fixture must include real component styles');
const assets = new Map([
  ['/', { contentType: 'text/html', body: '<!doctype html><html lang="zh"><head><meta charset="UTF-8"><link rel="icon" href="data:,"><link rel="stylesheet" href="/fixture.css"></head><body><div id="root"></div><script type="module" src="/fixture.js"></script></body></html>' }],
  ['/fixture.js', { contentType: 'text/javascript', body: script.code }],
  ['/fixture.css', { contentType: 'text/css', body: css.source }],
]);
const received = [];
const unexpected = [];
const pageErrors = [];
const evidence = { health: [], sample: {}, keys: [], operations: received };
let browser;

try {
  // launch() uses a fresh temporary Chromium profile, never the user's sessions.
  browser = await chromium.launch({
    executablePath: process.env.CHROME_PATH, headless: true,
    args: ['--window-position=-32000,-32000', '--no-proxy-server'],
  });
  const context = await browser.newContext({ locale: 'zh-CN', timezoneId: 'Asia/Shanghai', viewport: { width: 1280, height: 1000 }, serviceWorkers: 'block' });
  await context.routeWebSocket('**/*', (socket) => { unexpected.push(`WebSocket ${socket.url()}`); socket.close(); });
  await context.route('**/*', async (route) => {
    const request = route.request();
    try {
      const url = new URL(request.url());
      assert.equal(url.origin, origin, 'outside network denied');
      assert.equal(url.search, '');
      assert.equal(request.headers().authorization, undefined, 'no credentials');
      assert.equal(request.headers().cookie, undefined, 'no existing session');
      const asset = assets.get(url.pathname);
      if (asset) {
        assert.equal(request.method(), 'GET');
        assets.delete(url.pathname); // Duplicate asset requests are unexpected too.
        await route.fulfill({ status: 200, ...asset });
        return;
      }
      const expected = expectedOperations[received.length];
      assert.ok(expected, `extra operation: ${request.method()} ${url.pathname}`);
      assert.equal(url.pathname, expected.pathname);
      assert.equal(request.method(), expected.method);
      if (expected.operation) {
        const body = request.postDataJSON();
        assert.equal(body.operationName, expected.operation);
        assert.match(body.query, new RegExp(`^\\s*(query|mutation) ${expected.operation}\\b`));
        assert.deepEqual(body.variables, expected.variables);
      } else {
        assert.equal(request.postData(), null);
      }
      received.push(expected.operation ?? `${expected.method} ${expected.pathname}`);
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(expected.response) });
    } catch (error) {
      unexpected.push(`${request.method()} ${request.url()}: ${error.message}`);
      await route.abort('blockedbyclient');
    }
  });
  const page = await context.newPage();
  page.setDefaultTimeout(2500);
  page.on('pageerror', (error) => pageErrors.push(error.message));
  await page.goto(origin);

  async function tooltip(trigger, expectedText) {
    await trigger.hover();
    const visible = page.locator('[data-slot="tooltip-content"]');
    await expect(visible).toBeVisible();
    await expect(visible).toContainText(expectedText);
    await expect(visible).not.toContainText('probe_not_applicable:');
    const descriptionId = await trigger.getAttribute('aria-describedby');
    assert.ok(descriptionId, 'tooltip must describe its real trigger');
    await expect(page.locator(`[id="${descriptionId}"][role="tooltip"]`)).toContainText(expectedText);
    const text = await visible.innerText();
    await page.mouse.move(1200, 900, { steps: 5 });
    await expect(visible).toHaveCount(0);
    return text;
  }

  const idle = page.getByTestId('health-empty').locator('[aria-hidden="true"]');
  await expect(idle).toHaveCount(15);
  await expect(idle.first()).toBeVisible();
  await expect(idle.first()).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
  const mixed = page.getByTestId('health-mixed').locator(':scope > div > *');
  await expect(mixed).toHaveCount(15);
  await expect(mixed.nth(12)).toHaveClass(/bg-yellow-500/);
  await expect(mixed.nth(13)).toHaveAttribute('aria-hidden', 'true');
  await expect(mixed.last()).toHaveClass(/bg-blue-500/);
  await mixed.nth(13).hover();
  await expect(page.locator('[data-slot="tooltip-content"]')).toHaveCount(0);
  const partial = await tooltip(mixed.nth(12), '66.7%');
  assert.match(partial, /调用次数\s*3/);
  assert.doesNotMatch(partial, /来源|探针|吞吐率|首字延迟/);
  const single = await tooltip(mixed.last(), '成功 · 500ms');
  assert.doesNotMatch(single, /来源|保活|调用次数|吞吐率|fixture-model/);

  for (const [id, label, color, latency] of [
    [7001, '不适用', 'bg-muted-foreground/40', '1.3s'],
    [7002, '失败', 'bg-red-500', '425ms'],
    [7003, '成功', 'bg-green-500', '2.0s'],
  ]) {
    const cell = page.getByTestId(`health-${id}`);
    const trigger = cell.getByLabel(label, { exact: true });
    await expect(trigger).toBeVisible();
    assert.ok((await trigger.getAttribute('class')).split(' ').includes(color));
    const ticks = cell.locator('[data-slot="tooltip-trigger"]');
    await expect(ticks).toHaveCount(3);
    assert.equal(await ticks.nth(1).getAttribute('aria-label'), label, 'monitor stays chronologically between request buckets');
    await expect(ticks.nth(0)).toHaveClass(/bg-green-500/);
    await expect(ticks.nth(2)).toHaveClass(/bg-red-500/);
    if (id === 7001) {
      const stats = await tooltip(ticks.first(), '20.0 tok/s');
      assert.match(stats, /调用次数\s*10/);
      assert.match(stats, /成功率\s*100\.0%/);
      assert.match(stats, /首字延迟\s*120ms/);
      assert.doesNotMatch(stats, /来源|探针|统计时间/);
    }
    const text = await tooltip(trigger, `${label} · ${latency}`);
    await trigger.focus();
    const keyboardTooltip = page.locator('[data-slot="tooltip-content"]');
    await expect(keyboardTooltip.locator(':scope > div').first()).toHaveText(`${label} · ${latency}`);
    await expect(keyboardTooltip.locator(':scope > div').first()).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(keyboardTooltip).toHaveCount(0);
    assert.ok(!text.includes(model));
    assert.doesNotMatch(text, /来源|监控|探针|探测|调用次数/);
    evidence.health.push({ label, color, tooltip: text });
  }

  const notice = page.getByTestId('sample-notice');
  await expect(notice.getByText('探针不适用', { exact: true })).toBeVisible();
  await expect(notice.getByText('站方提示', { exact: true })).toBeVisible();
  const noticeReason = notice.locator('pre').last();
  assert.equal(await noticeReason.textContent(), reason, 'strip prefix/surrounding whitespace only');
  await expect(noticeReason).not.toHaveClass(/text-destructive/);
  await expect(notice.locator('[data-slot="badge"]').first()).not.toHaveClass(/\bbg-destructive\b/);
  await expect(notice.locator('time')).toHaveAttribute('datetime', new Date(timestamp).toISOString());
  await expect(notice.locator('time')).toHaveText('2026/12/04 12:30:15');
  await expect(notice.getByText('1.25 秒', { exact: true })).toBeVisible();
  await expect(page.getByTestId('sample-failure').getByText('失败', { exact: true })).toHaveClass(/bg-destructive/);
  await expect(page.getByTestId('sample-failure').locator('pre').last()).toHaveClass(/text-destructive/);
  await expect(page.getByTestId('sample-success').getByText('OK', { exact: true })).toHaveClass(/bg-secondary/);
  evidence.sample = { text: await notice.innerText(), reasonClass: await noticeReason.getAttribute('class') };
  await expect(page.locator('body')).not.toContainText('probe_not_applicable:');

  await page.getByRole('button', { name: '打开密钥管理夹具' }).click();
  const dialog = page.getByRole('dialog', { name: '密钥管理' });
  await expect(dialog).toBeVisible();
  const rows = dialog.locator('tbody tr');
  await expect(rows).toHaveCount(5);
  assert.deepEqual(await rows.locator('code').allTextContents(), keys.map(maskKey));
  await expect(rows.nth(4).getByText('已禁用', { exact: true })).toBeVisible();
  const individual = rows.nth(0).getByRole('button').first();
  await tooltip(individual, '测试该密钥');
  await individual.click();
  await expect(rows.nth(0).getByText('探针不适用', { exact: true })).toBeVisible();
  assert.equal(received.filter((op) => op === 'TestChannelAPIKey').length, 1, 'individual action tests only its key');

  for (const index of [1, 2, 3]) await rows.nth(index).getByRole('checkbox').check();
  await dialog.getByRole('button', { name: '测试选中 (3)', exact: true }).click();
  await expect(rows.nth(3).getByText('探针不适用', { exact: true })).toBeVisible();
  for (const [index, label, color, latency] of [
    [0, '探针不适用', 'text-foreground', '1.25s'],
    [1, '失败', 'bg-destructive', '0.42s'],
    [2, '成功', 'bg-green-100', '2.00s'],
    [3, '探针不适用', 'text-foreground', '0.10s'],
  ]) {
    const row = rows.nth(index);
    const status = row.locator('[data-slot="badge"]');
    await expect(status).toHaveText(label);
    const classes = await status.getAttribute('class');
    assert.ok(classes.split(' ').includes(color));
    if (index === 0 || index === 3) {
      await expect(status).not.toHaveClass(/(?:^| )(?:bg-destructive|bg-green-100|bg-red-500)(?: |$)/);
    }
    await expect(row.locator('td').nth(3)).toHaveText(latency);
    evidence.keys.push({ key: maskKey(keys[index]), label, classes, latency });
  }
  const keyNotice = rows.nth(0).getByText(reason, { exact: true });
  await expect(keyNotice).toBeVisible();
  assert.equal(await keyNotice.textContent(), reason, 'key reason preserves internal whitespace');
  await expect(keyNotice.locator('..')).toHaveClass(/text-muted-foreground/);
  await expect(rows.nth(1).getByText('上游返回 HTTP 503', { exact: true }).locator('..')).toHaveClass(/text-destructive/);
  assert.deepEqual(await rows.locator('code').allTextContents(), keys.map(maskKey), 'testing must preserve key order');
  await expect(rows.nth(4).getByText('已禁用', { exact: true })).toBeVisible();
  await expect(dialog).not.toContainText('probe_not_applicable:');
  await dialog.getByRole('button', { name: '关闭', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await page.close();
  assert.deepEqual(unexpected, [], 'deny all unexpected requests, including credential writes');
  assert.deepEqual(pageErrors, []);
  assert.equal(assets.size, 0);
  assert.equal(received.length, expectedOperations.length);
  evidence.elapsedMs = Math.round(performance.now() - started);
  console.log(JSON.stringify(evidence, null, 2));
} finally {
  await browser?.close();
  if (unexpected.length || pageErrors.length) console.error({ unexpected, pageErrors });
}
