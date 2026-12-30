import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import ts from 'typescript';

const source = readFileSync(join(import.meta.dirname, 'health-ticks.ts'), 'utf8');
const { outputText } = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 } });
const { healthTicks, probeTone } = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);

test('idle is blank, mixed success rates can be green, yellow or red', () => {
  assert.equal(probeTone(0, 0), 'empty');
  assert.equal(probeTone(9, 10), 'healthy');
  assert.equal(probeTone(8, 10), 'warning');
  assert.equal(probeTone(1, 2), 'warning');
  assert.equal(probeTone(2, 5), 'error');
  assert.equal(probeTone(0, 1), 'error');
});

// Thirteen 5-minute buckets ending at 22:00, as the 5m probe setting returns them.
const end = Date.UTC(2026, 10, 30, 14, 0) / 1000;
const points = Array.from({ length: 13 }, (_, i) => ({ timestamp: end - (12 - i) * 300 }));
const layout = (monitor) => healthTicks(points, monitor).map((tick) => (tick.kind === 'monitor' ? 'M' : tick.point.timestamp));

test('a monitor sample older than the visible buckets is not shown as the latest state', () => {
  const ticks = layout({ probed_at: (end - 5 * 3600) * 1000 });
  assert.deepEqual(ticks, points.map((point) => point.timestamp));
});

test('a monitor sample sits between the buckets around its probe time', () => {
  const ticks = layout({ probed_at: (end - 7 * 60) * 1000 });
  assert.equal(ticks.indexOf('M'), ticks.indexOf(end - 600) + 1);
  assert.equal(ticks.at(-1), end);
});

test('a sample newer than every bucket stays at the right edge', () => {
  assert.equal(layout({ probed_at: (end + 90) * 1000 }).at(-1), 'M');
});

test('without buckets there is no time axis to place a sample on', () => {
  assert.deepEqual(healthTicks([], { probed_at: end * 1000 }), []);
});

test('a visible monitor sample leaves the strip when the bucket window advances', () => {
  const monitor = { probed_at: (end - 60) * 1000 };
  assert.equal(healthTicks(points, monitor).some((tick) => tick.kind === 'monitor'), true);
  const laterPoints = points.map((point) => ({ timestamp: point.timestamp + 2 * 3600 }));
  assert.deepEqual(healthTicks(laterPoints, monitor), laterPoints.map((point) => ({ kind: 'point', point })));
});

const reading = (id, seconds, ok) => ({ id, probed_at: (end + seconds) * 1000, ok, model: 'reader', latency_ms: 1600 });

test('keepalive failures and successes share the time axis without replacing newer monitor results', () => {
  const keepalives = [reading('new', 60, true), reading('old', -120, false), reading('expired', -3800, true)];
  const ticks = healthTicks(points, { probed_at: (end + 20) * 1000 }, { keepalives, now: end * 1000 });
  assert.equal(ticks.length, 15);
  assert.deepEqual(ticks.slice(-4).map(t => t.kind === 'keepalive' ? t.keepalive.ok : t.kind), [false, 'point', 'monitor', true]);
  assert.equal(ticks[0].kind, 'keepalive');
  assert.equal(ticks[0].keepalive.id, 'expired');
});

test('keepalive samples use their own one-day freshness window even when probe buckets are shorter', () => {
  const keepalives = [reading('older-than-buckets', -4200, true), reading('expired', -86401, false)];
  const ticks = healthTicks(points, undefined, { keepalives, now: end * 1000 });
  assert.ok(ticks.some((tick) => tick.kind === 'keepalive' && tick.keepalive.id === 'older-than-buckets'));
  assert.equal(ticks.some((tick) => tick.kind === 'keepalive' && tick.keepalive.id === 'expired'), false);
});

test('no probe history uses a one-day horizon, and a single visible slot only shows the latest result', () => {
  const keepalives = [reading('recent', 0, false), reading('expired', -86401, true)];
  assert.deepEqual(healthTicks([], undefined, { keepalives, now: end * 1000 }), [{ kind: 'keepalive', keepalive: keepalives[0] }]);
  assert.deepEqual(healthTicks(points, { probed_at: (end + 1) * 1000 }, { limit: 1, keepalives }).map(t => t.kind), ['monitor']);
});
