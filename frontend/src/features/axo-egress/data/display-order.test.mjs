import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const { outputText } = ts.transpileModule(readFileSync(new URL('./display-order.ts', import.meta.url), 'utf8'), {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
});
const { orderAccounts, orderGroups, parseDisplayOrder, replaceAccountOrder } = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);
const accounts = (names) => names.map((name, id) => ({ name, id: id + 1 }));

test('unmarked accounts precede numeric suffixes and leading ordinals sort numerically', () => {
  for (const [input, expected] of [
    [['NOFX 3', 'NOFX', 'NOFX 10', 'NOFX 2', 'NOFX 1', 'NOFX 0'], ['NOFX', 'NOFX 0', 'NOFX 1', 'NOFX 2', 'NOFX 3', 'NOFX 10']],
    [['千刀 2', '千刀'], ['千刀', '千刀 2']],
    [['2林夕-5.5', '林夕-5.5'], ['林夕-5.5', '2林夕-5.5']],
    [['10', '2', '0', '1'], ['0', '1', '2', '10']],
  ]) {
    assert.deepEqual(orderAccounts(accounts(input), []).map((row) => row.name), expected);
  }
});

test('saved manual order survives a round trip; new accounts append naturally and missing ids are ignored', () => {
  const rows = accounts(['NOFX', 'NOFX 2', 'NOFX 3', 'NOFX 10', 'NOFX 4']);
  const saved = parseDisplayOrder(JSON.stringify({ groups: ['NOFX'], accounts: [99, 3, 1, 2] }));
  assert.deepEqual(orderAccounts(rows, saved.accounts).map((row) => row.id), [3, 1, 2, 5, 4]);
  assert.deepEqual(rows.map((row) => row.id), [1, 2, 3, 4, 5]);
});

test('reordering one group preserves manual order in other groups and does not duplicate ids', () => {
  assert.deepEqual(replaceAccountOrder([7, 9, 2, 1], [1, 3, 2]), [7, 9, 1, 3, 2]);
  const groups = [['NOFX', []], ['千刀', []], ['new', []]];
  assert.deepEqual(orderGroups(groups, ['千刀', 'deleted', 'NOFX']).map(([name]) => name), ['千刀', 'NOFX', 'new']);
});

test('malformed saved orders cannot become account or group identities', () => {
  for (const value of [null, { groups: [], accounts: ['2'] }, { groups: [1], accounts: [] }, { groups: [], accounts: [-1] }]) {
    assert.throws(() => parseDisplayOrder(JSON.stringify(value)));
  }
  assert.deepEqual(parseDisplayOrder(null), { groups: [], accounts: [] });
});
