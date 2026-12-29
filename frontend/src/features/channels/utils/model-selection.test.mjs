import assert from 'node:assert/strict';
import test from 'node:test';
import { mappingIssue, mappingPatch, mappingValues, modelOptions, unusedAliases } from './model-selection.ts';

const saved = { from: 'private', to: 'old-upstream' };
const base = { supportedModels: ['current'], settings: { modelMappings: [saved], hideOriginalModels: true } };

test('a missing target can be retained, but never validates a new or changed mapping', () => {
  const before = mappingValues(base);
  const added = { from: 'second', to: 'current' };
  const draft = { ...before, modelMappings: [saved, added] };
  assert.deepEqual(mappingPatch(before, draft, base), { modelMappings: [saved, added] });
  assert.equal(mappingPatch(before, draft, { ...base, supportedModels: ['replacement'] }), null);
  assert.equal(mappingPatch(before, { ...before, modelMappings: [{ ...saved, from: 'edited' }] }, base), null);
  assert.equal(mappingIssue(saved, [saved], base.supportedModels, 0), 'targetInvalid');
});

test('concurrent mapping changes stop a conflicting save, without blocking an independent prefix edit', () => {
  const before = mappingValues(base);
  const latest = { ...base, settings: { ...base.settings, modelMappings: [{ from: 'elsewhere', to: 'current' }] } };
  assert.equal(mappingPatch(before, { ...before, modelMappings: [] }, latest), null);
  assert.deepEqual(mappingPatch(before, { ...before, extraModelPrefix: 'local/' }, latest), { extraModelPrefix: 'local/' });
});

test('directory duplicates and whitespace do not create blank options or bypass an occupied alias', () => {
  const names = [' alpha ', 'alpha', '  ', 'ALPHA', 'beta'];
  const mappings = [{ from: ' alpha ', to: 'target' }, { from: 'beta', to: 'target' }];
  assert.deepEqual(modelOptions(names), ['alpha', 'ALPHA', 'beta']);
  assert.deepEqual(unusedAliases(names, mappings), ['ALPHA']);
  assert.deepEqual(unusedAliases(names, mappings, 0), ['alpha', 'ALPHA']);
  assert.equal(mappingIssue({ from: 'alpha', to: 'target' }, mappings, ['target'], 1), 'duplicateAlias');
  assert.equal(mappingIssue({ from: 'alpha', to: 'target' }, mappings, ['target'], 0), null);
  assert.equal(mappingIssue({ from: 'custom', to: ' ' }, mappings, ['target']), 'validationRequired');
});
