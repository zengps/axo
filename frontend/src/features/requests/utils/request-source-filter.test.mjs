import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_REQUEST_SOURCE_FILTER,
  getRequestSourceInFilter,
  isDefaultRequestSourceFilter,
  parseRequestSourceFilter,
  serializeRequestSourceFilter,
  updateRequestSourceFilter,
} from './request-source-filter.ts';

test('request source defaults to external API calls and supports explicit all plus legacy links', () => {
  assert.deepEqual(DEFAULT_REQUEST_SOURCE_FILTER, ['api']);
  assert.deepEqual(parseRequestSourceFilter({}), ['api']);
  assert.deepEqual(parseRequestSourceFilter({ source: undefined }), ['api']);
  assert.deepEqual(parseRequestSourceFilter({ source: 'all' }), ['all']);
  assert.deepEqual(parseRequestSourceFilter({ source: '["all"]' }), ['all']);
  assert.deepEqual(parseRequestSourceFilter({ source: 'api' }), ['api']);
  assert.deepEqual(parseRequestSourceFilter({ source: 'all,api' }), ['all']);
  assert.deepEqual(parseRequestSourceFilter({ source: 'playground' }), ['test']);
  assert.deepEqual(parseRequestSourceFilter({ source: '["api","monitor","test"]' }), ['all']);
  assert.deepEqual(parseRequestSourceFilter({ source: 'unknown' }), ['api']);
  assert.deepEqual(parseRequestSourceFilter({ source: '' }), ['api']);
});

test('selecting all remains an explicit non-default selection through URL round trips and refresh', () => {
  const next = updateRequestSourceFilter(['api'], ['api', 'all']);
  assert.deepEqual(next, ['all']);
  const searchValue = serializeRequestSourceFilter(next);
  assert.deepEqual(searchValue, ['all']);
  assert.deepEqual(parseRequestSourceFilter({ source: searchValue }), ['all']);

  assert.deepEqual(updateRequestSourceFilter(['all'], ['all', 'monitor']), ['monitor']);
  assert.deepEqual(updateRequestSourceFilter(['all'], ['all', 'api']), ['api']);
  assert.deepEqual(updateRequestSourceFilter(['all'], []), ['api']);
  assert.deepEqual(updateRequestSourceFilter(['api', 'monitor'], ['api', 'monitor', 'test']), ['all']);
  assert.deepEqual(updateRequestSourceFilter(['api'], []), ['api']);
});

test('reset and default URL writes return to external requests while explicit selections and test aliases keep existing semantics', () => {
  assert.deepEqual(serializeRequestSourceFilter(['api']), []);
  assert.deepEqual(serializeRequestSourceFilter([]), []);
  assert.deepEqual(serializeRequestSourceFilter(['all']), ['all']);
  assert.deepEqual(serializeRequestSourceFilter(['monitor']), ['monitor']);
  assert.deepEqual(serializeRequestSourceFilter(['test']), ['test']);

  assert.deepEqual(getRequestSourceInFilter(['api']), ['api']);
  assert.deepEqual(getRequestSourceInFilter([]), ['api']);
  assert.equal(getRequestSourceInFilter(['all']), undefined);
  assert.equal(getRequestSourceInFilter(['api', 'monitor', 'test']), undefined);
  assert.deepEqual(getRequestSourceInFilter(['monitor']), ['monitor']);
  assert.deepEqual(getRequestSourceInFilter(['test']), ['test', 'playground']);
  assert.deepEqual(getRequestSourceInFilter(['api', 'test']), ['api', 'test', 'playground']);

  assert.equal(isDefaultRequestSourceFilter(['api']), true);
  assert.equal(isDefaultRequestSourceFilter(['all']), false);
});
