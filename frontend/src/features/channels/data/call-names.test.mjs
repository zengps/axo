import assert from 'node:assert/strict';
import test from 'node:test';
import { callNames } from './call-names.ts';

const row = (status, names) => ({ status, settings: { modelMappings: names.map((from) => ({ from, to: 'upstream' })) } });

test('call names use all configured aliases once, ordered without inventing missing families', () => {
  const rows = [row('disabled', ['ds', 'mm', 'any']), row('enabled', ['glm', 'opus', 'any', 'new-alias', 'gpt', '']), row('archived', ['old'])];
  assert.deepEqual(callNames(rows, []), ['any', 'gpt', 'glm', 'ds', 'mm', 'opus', 'new-alias']);
  assert.deepEqual(callNames(rows, ['enabled']), ['any', 'gpt', 'glm', 'opus', 'new-alias']);
  assert.deepEqual(callNames(rows, ['archived']), ['old']);
});

test('empty mappings and upstream-only channels do not manufacture aliases', () => {
  assert.deepEqual(callNames([{status:'enabled'}, row('enabled',[])], []), []);
  assert.deepEqual(callNames([row('disabled', ['  ', 'CUSTOM', 'custom'])], []), ['custom', 'CUSTOM'].sort((a,b)=>a.localeCompare(b)));
});
