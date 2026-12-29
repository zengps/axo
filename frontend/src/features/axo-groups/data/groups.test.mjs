import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { createServer } from 'vite';
import { QueryClient, QueryObserver } from '@tanstack/react-query';

// The fetch substitute checks transport shape only; it never sends a real request.
test('participation PUT accepts every 2xx body shape and preserves auth and error handling', async (t) => {
  const originals = new Map(['fetch', 'localStorage', 'sessionStorage'].map((key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)]));
  const values = new Map([['axonhub_access_token', 'test-owner-token']]);
  const local = {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, String(value)),
    removeItem: (key) => values.delete(key),
  };
  const session = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
  Object.defineProperty(globalThis, 'localStorage', { value: local, configurable: true });
  Object.defineProperty(globalThis, 'sessionStorage', { value: session, configurable: true });
  const server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  try {
    const { groupsApi, saveGroupParticipation } = await server.ssrLoadModule('/src/features/axo-groups/data/groups.ts');
    const input = { group: 'literal/group-a', channel_id: 42, enabled: false };
    const statuses = [200, 201, 202, 204, 205, 206, 299];
    let requestCount = 0;
    for (const status of statuses) {
      Object.defineProperty(globalThis, 'fetch', { configurable: true, value: async (path, options) => {
        requestCount++;
        assert.equal(path, '/admin/axo/groups/participation');
        assert.equal(options.method, 'PUT');
        assert.deepEqual(JSON.parse(options.body), input);
        assert.equal(options.headers.Authorization, 'Bearer test-owner-token');
        assert.equal(options.headers['X-Project-ID'], 'project-a');
        assert.equal(options.headers['Content-Type'], 'application/json');
        return {
          ok: true, status,
          headers: new Headers({ 'content-type': 'application/json' }),
          json: () => { throw new Error('A successful participation body must not be parsed'); },
        };
      } });
      assert.equal(await groupsApi.participation(input, 'project-a'), undefined);
    }
    assert.equal(requestCount, statuses.length);

    await t.test('an acknowledged switch unlocks while a slow refresh is outstanding; an older poll cannot restore it', async () => {
      const client = new QueryClient();
      const key = ['axo', 'groups', 'project-a'];
      const other = ['axo', 'groups', 'project-b'];
      const original = { groups: ['any', 'other'].map((name) => ({ name, members: Array.from({ length: 52 }, (_, i) => ({ channel_id: i + 1, participation_enabled: true })) })) };
      client.setQueryData(key, original);
      client.setQueryData(other, original);
      const direct = ['axo', 'groups', 'preview', 'project-a', 'any', 'failover'];
      const mapped = [...direct, { api_key_id: 1 }];
      client.setQueryData(direct, { inbound_model: 'any', mapped_model: null, members: original.groups[0].members });
      client.setQueryData(mapped, { inbound_model: 'any', mapped_model: 'other', members: original.groups[1].members });
      const reads = [];
      const observer = new QueryObserver(client, { queryKey: key, retry: false, queryFn: ({ signal }) => new Promise((resolve) => reads.push({ resolve, signal })) });
      const unsubscribe = observer.subscribe(() => {});
      let acknowledge;
      Object.defineProperty(globalThis, 'fetch', { configurable: true, value: () => new Promise((resolve) => { acknowledge = resolve; }) });
      const selected = () => client.getQueryData(key).groups[0].members[41].participation_enabled;
      try {
        assert.equal(reads.length, 1);
        const edit = saveGroupParticipation(client, { projectId: 'project-a', input: { group: 'any', channel_id: 42, enabled: false } });
        let confirmed = false;
        void edit.then(() => { confirmed = true; });
        assert.equal(selected(), true, 'do not show saved before PUT succeeds');
        acknowledge({ ok: true, status: 204 });
        await new Promise((resolve) => setImmediate(resolve));
        assert.equal(confirmed, true, 'the outstanding second snapshot does not extend the save');
        assert.equal(selected(), false);
        assert.equal(reads[0].signal.aborted, true);
        assert.equal(reads.length, 2);
        reads[0].resolve(original);
        await new Promise((resolve) => setImmediate(resolve));
        assert.equal(selected(), false, 'late pre-save snapshot cannot bounce the switch');
        assert.equal(client.getQueryData(key).groups[1].members[41].participation_enabled, true);
        assert.equal(client.getQueryData(key).groups[0].members[40].participation_enabled, true);
        assert.equal(client.getQueryData(other).groups[0].members[41].participation_enabled, true);
        assert.equal(client.getQueryData(direct).members[41].participation_enabled, false);
        assert.equal(client.getQueryData(mapped).members[41].participation_enabled, true);
        assert.equal(client.getQueryState(direct).isInvalidated, true);
        reads[1].resolve(client.getQueryData(key));
        await edit;
      } finally {
        unsubscribe();
        client.clear();
        for (const read of reads) read.resolve(original);
      }
    });

    await t.test('an abandoned project read is cancellation, not a late sign-out or recoverable failure', async () => {
      const controller = new AbortController();
      let respond;
      Object.defineProperty(globalThis, 'fetch', { configurable: true, value: (_url, { signal }) => {
        assert.equal(signal, controller.signal);
        return new Promise((resolve) => { respond = resolve; });
      } });
      const read = groupsApi.preview({ api_path: 'anthropic_messages', inbound_model: 'a', stream: false }, 'A', controller.signal);
      controller.abort();
      respond(Response.json({ error: 'old session' }, { status: 401 }));
      await assert.rejects(read, { name: 'AbortError' });
      assert.equal(values.get('axonhub_access_token'), 'test-owner-token');
    });

    Object.defineProperty(globalThis, 'fetch', { configurable: true, value: async () => ({
      ok: false, status: 403, statusText: 'Forbidden',
      json: async () => ({ message: 'Owner required' }),
    }) });
    await assert.rejects(groupsApi.participation(input), (error) => error.status === 403 && error.message === 'Owner required');

    Object.defineProperty(globalThis, 'fetch', { configurable: true, value: async () => ({
      ok: false, status: 401, statusText: 'Unauthorized',
      json: async () => ({ message: 'Expired session' }),
    }) });
    await assert.rejects(groupsApi.participation(input), (error) => error.status === 401);
    assert.equal(values.get('axonhub_access_token'), undefined);
  } finally {
    await server.close();
    for (const [key, descriptor] of originals) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete globalThis[key];
    }
  }
});
