export const REQUEST_SOURCE_ALL = 'all' as const;
export const REQUEST_SOURCE_VALUES = ['api', 'monitor', 'test'] as const;
export type RequestSourceValue = (typeof REQUEST_SOURCE_VALUES)[number];
export type RequestSourceFilterValue = typeof REQUEST_SOURCE_ALL | RequestSourceValue;

export const DEFAULT_REQUEST_SOURCE_FILTER: readonly RequestSourceFilterValue[] = ['api'];

const REQUEST_SOURCE_SEARCH_KEY = 'source';

function parseSearchStringArray(value: unknown): string[] {
  if (Array.isArray(value)) {
    return value.filter((item): item is string => typeof item === 'string' && item.length > 0);
  }

  if (typeof value !== 'string' || value.length === 0) {
    return [];
  }

  try {
    const parsed = JSON.parse(value);
    if (Array.isArray(parsed)) {
      return parsed.filter((item): item is string => typeof item === 'string' && item.length > 0);
    }
  } catch {
    // Fall through to comma-separated search values.
  }

  return value
    .split(',')
    .map((item) => item.trim())
    .filter(Boolean);
}

function normalizeActualSources(values: readonly string[]): RequestSourceValue[] {
  const selected = new Set<RequestSourceValue>();
  for (const value of values) {
    if (value === 'api' || value === 'monitor') {
      selected.add(value);
    } else if (value === 'test' || value === 'playground') {
      selected.add('test');
    }
  }
  return REQUEST_SOURCE_VALUES.filter((value) => selected.has(value));
}

function toCanonicalFilter(values: readonly string[]): RequestSourceFilterValue[] | null {
  if (values.includes(REQUEST_SOURCE_ALL)) {
    return values.every((value) => value === REQUEST_SOURCE_ALL) ? [REQUEST_SOURCE_ALL] : null;
  }

  const actual = normalizeActualSources(values);
  if (actual.length === 0) {
    return null;
  }
  if (actual.length === REQUEST_SOURCE_VALUES.length) {
    return [REQUEST_SOURCE_ALL];
  }
  return actual;
}

/**
 * Parse the request-log `source` URL search value.
 *
 * Missing source means the default external API view; `all` (or selecting every
 * source) is the only explicit way to request every source. Legacy `playground`
 * links remain part of `test`, matching the existing test filter semantics.
 */
export function parseRequestSourceFilter(search: Record<string, unknown>): RequestSourceFilterValue[] {
  const hasSource = Object.prototype.hasOwnProperty.call(search, REQUEST_SOURCE_SEARCH_KEY);
  const raw = search[REQUEST_SOURCE_SEARCH_KEY];
  if (!hasSource || raw === undefined || raw === null) {
    return [...DEFAULT_REQUEST_SOURCE_FILTER];
  }

  const values = parseSearchStringArray(raw);
  if (values.includes(REQUEST_SOURCE_ALL)) {
    return [REQUEST_SOURCE_ALL];
  }
  return toCanonicalFilter(values) ?? [...DEFAULT_REQUEST_SOURCE_FILTER];
}

/**
 * Reconcile empty selection and the exclusive `all` option while preserving the
 * existing multi-select combinations of api/monitor/test.
 */
export function updateRequestSourceFilter(
  previous: readonly string[],
  next: readonly string[],
): RequestSourceFilterValue[] {
  if (previous.length === next.length && previous.every((value, index) => value === next[index])) {
    return toCanonicalFilter(previous) ?? [...DEFAULT_REQUEST_SOURCE_FILTER];
  }

  const previousHasAll = previous.includes(REQUEST_SOURCE_ALL);
  const nextHasAll = next.includes(REQUEST_SOURCE_ALL);
  if (nextHasAll && !previousHasAll) {
    return [REQUEST_SOURCE_ALL];
  }

  const values = previousHasAll && nextHasAll
    ? next.filter((value) => value !== REQUEST_SOURCE_ALL)
    : next;
  return toCanonicalFilter(values) ?? [...DEFAULT_REQUEST_SOURCE_FILTER];
}

/** Convert the UI selection into the server-side `sourceIn` where clause. */
export function getRequestSourceInFilter(sourceFilter: readonly string[]): string[] | undefined {
  if (sourceFilter.includes(REQUEST_SOURCE_ALL)) {
    return undefined;
  }

  const actual = normalizeActualSources(sourceFilter);
  if (actual.length === 0) {
    return ['api'];
  }
  if (actual.length === REQUEST_SOURCE_VALUES.length) {
    return undefined;
  }

  return actual.flatMap((source) => (source === 'test' ? ['test', 'playground'] : [source]));
}

export function isDefaultRequestSourceFilter(sourceFilter: readonly string[]): boolean {
  const canonical = toCanonicalFilter(sourceFilter) ?? [...DEFAULT_REQUEST_SOURCE_FILTER];
  return canonical.length === DEFAULT_REQUEST_SOURCE_FILTER.length
    && canonical.every((value, index) => value === DEFAULT_REQUEST_SOURCE_FILTER[index]);
}

/** Canonical URL search value; the default external view is represented by no source parameter. */
export function serializeRequestSourceFilter(sourceFilter: readonly string[]): RequestSourceFilterValue[] {
  return isDefaultRequestSourceFilter(sourceFilter)
    ? []
    : (toCanonicalFilter(sourceFilter) ?? [...DEFAULT_REQUEST_SOURCE_FILTER]);
}
