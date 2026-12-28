import assert from 'node:assert/strict'
import { mkdtemp, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import loader from '../contributors.data.js'
import {
  CONTRIBUTORS_REPO_URL,
  emptyContributorsData,
  fetchContributors,
  hasContributors,
  normalizeContributors,
  shouldReplaceSnapshot
} from '../.vitepress/contributors-source.js'

const snapshot = {
  generatedAt: '2026-12-28T01:00:00Z',
  stats: { contributors: 2, commits: 10, stars: 42 },
  activeContributors: [{ login: 'alice', htmlUrl: 'https://github.com/alice' }],
  contributors: [{ login: 'bob', htmlUrl: 'https://github.com/bob' }]
}

function configureBuild(t, localPath) {
  const { NODE_ENV, CONTRIBUTORS_JSON_PATH } = process.env
  t.after(() => {
    for (const [key, value] of Object.entries({ NODE_ENV, CONTRIBUTORS_JSON_PATH })) {
      if (value === undefined) delete process.env[key]
      else process.env[key] = value
    }
  })
  process.env.NODE_ENV = 'production'
  if (localPath) process.env.CONTRIBUTORS_JSON_PATH = localPath
  else delete process.env.CONTRIBUTORS_JSON_PATH
}

test('production builds include both contributor groups and allow live updates', async (t) => {
  configureBuild(t)
  const log = t.mock.method(console, 'info', () => {})
  t.mock.method(globalThis, 'fetch', async () => Response.json(snapshot))
  const data = await loader.load()
  assert.deepEqual(log.mock.calls[0].arguments.slice(1), [snapshot.generatedAt, snapshot.stats])
  assert.equal(data.live, true)
  assert.deepEqual(data.stats, snapshot.stats)
  assert.equal(data.generatedAt, snapshot.generatedAt)
  assert.equal(data.activeContributors[0].login, 'alice')
  assert.equal(data.contributors[0].login, 'bob')
})

test('a transient server error gets one build retry with the same deadline', async (t) => {
  configureBuild(t)
  t.mock.method(console, 'info', () => {})
  const request = t.mock.method(globalThis, 'fetch', async () => Response.json(snapshot))
  request.mock.mockImplementationOnce(async () => new Response(null, { status: 503 }))
  const data = await loader.load()
  assert.equal(data.generatedAt, snapshot.generatedAt)
  const calls = request.mock.calls
  assert.equal(calls.length, 2)
  assert.equal(calls[0].arguments[1].signal, calls[1].arguments[1].signal)
})

test('a failed build fetch leaves the browser able to retry', async (t) => {
  configureBuild(t)
  t.mock.method(console, 'warn', () => {})
  const request = t.mock.method(globalThis, 'fetch', async () => new Response(null, { status: 503 }))
  assert.deepEqual(await loader.load(), { ...emptyContributorsData(), live: true })
  assert.equal(request.mock.callCount(), 2)
})

test('browser fetches do not retry server errors', async (t) => {
  const request = t.mock.method(globalThis, 'fetch', async () => new Response(null, { status: 503 }))
  await assert.rejects(fetchContributors(), /HTTP 503/)
  assert.equal(request.mock.callCount(), 1)
})

test('a local override skips both network requests', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'contributors-'))
  t.after(() => rm(dir, { recursive: true, force: true }))
  const path = join(dir, 'snapshot.json')
  await writeFile(path, JSON.stringify(snapshot))
  configureBuild(t, path)
  const request = t.mock.method(globalThis, 'fetch', async () => Response.json(snapshot))
  const data = await loader.load()
  assert.equal(request.mock.callCount(), 0)
  assert.equal(data.live, false)
  assert.deepEqual(data.stats, snapshot.stats)
})

test('empty lists and invalid timestamps are rejected at fetch time', async (t) => {
  let payload
  t.mock.method(globalThis, 'fetch', async () => Response.json(payload))
  for (const invalid of [
    { generatedAt: 'invalid' },
    { contributors: [null], activeContributors: [] },
    { contributors: 'invalid' }
  ]) {
    payload = { ...snapshot, ...invalid }
    await assert.rejects(fetchContributors(), /Invalid contributor/)
  }
})

test('decimal count strings are accepted without turning missing values into zero', async (t) => {
  const stats = { contributors: '2', commits: '10', stars: '0' }
  t.mock.method(globalThis, 'fetch', async () => Response.json({ ...snapshot, stats }))
  assert.deepEqual((await fetchContributors()).stats, { contributors: 2, commits: 10, stars: 0 })

  for (const stars of [undefined, null, '', ' ', false, -1, '-1', '1.5', '1e3', '9007199254740992']) {
    const data = normalizeContributors({ ...snapshot, stats: { ...stats, stars } })
    assert.deepEqual(data.stats, { contributors: 2, commits: 10, stars: null })
  }
})

test('production builds keep both contributor groups when stats are missing', async (t) => {
  configureBuild(t)
  t.mock.method(console, 'info', () => {})
  t.mock.method(globalThis, 'fetch', async () => Response.json({ ...snapshot, stats: undefined }))
  const data = await loader.load()
  assert.deepEqual(data.stats, { contributors: null, commits: null, stars: null })
  assert.equal(data.activeContributors[0].login, 'alice')
  assert.equal(data.contributors[0].login, 'bob')
  assert.equal(data.live, true)
})

test('partial stats allow a first load but never overwrite a saved snapshot', async (t) => {
  let stats
  const generatedAt = '2026-12-28T02:00:00Z'
  t.mock.method(globalThis, 'fetch', async () => Response.json({ ...snapshot, generatedAt, stats }))
  for (const [field, value] of [['contributors', 0], ['commits', '1,234'], ['stars', undefined]]) {
    stats = { ...snapshot.stats, [field]: value }
    const partial = await fetchContributors()
    assert.deepEqual(partial.stats, { ...snapshot.stats, [field]: null })
    assert.equal(shouldReplaceSnapshot(emptyContributorsData(), partial), true)
    assert.equal(shouldReplaceSnapshot(snapshot, partial), false)
    assert.equal(shouldReplaceSnapshot(partial, snapshot), false)
    assert.equal(shouldReplaceSnapshot(partial, {
      ...snapshot,
      generatedAt: '2026-12-28T03:00:00Z',
      stats: { contributors: 2, commits: 0, stars: 0 }
    }), true)
  }
})

test('hasContributors tolerates absent or malformed groups', () => {
  for (const data of [null, undefined, {}, { stats: snapshot.stats }, { contributors: 'invalid' }]) {
    assert.equal(hasContributors(data), false)
  }
  assert.equal(hasContributors({ activeContributors: snapshot.activeContributors }), true)
  assert.equal(hasContributors({ contributors: snapshot.contributors }), true)
})

test('only a newer usable snapshot replaces the current one', () => {
  const fresh = { ...snapshot, generatedAt: '2026-12-28T02:00:00Z' }
  assert.equal(shouldReplaceSnapshot(emptyContributorsData(), snapshot), true)
  assert.equal(shouldReplaceSnapshot(snapshot, fresh), true)
  assert.equal(shouldReplaceSnapshot(fresh, snapshot), false)
  assert.equal(shouldReplaceSnapshot(snapshot, snapshot), false)
  assert.equal(shouldReplaceSnapshot(snapshot, { ...fresh, generatedAt: 'invalid' }), false)
  assert.equal(shouldReplaceSnapshot(snapshot, {
    ...fresh,
    contributors: [],
    activeContributors: []
  }), false)
})

test('unsafe profile links are dropped and unsafe avatars use the placeholder', () => {
  const data = normalizeContributors({
    ...snapshot,
    htmlUrl: 'javascript:void(0)',
    activeContributors: [{ ...snapshot.activeContributors[0], htmlUrl: 'file:///tmp/profile' }],
    contributors: [
      { ...snapshot.contributors[0], avatarUrl: 'data:text/plain,avatar' },
      { login: 'invalid', htmlUrl: 'javascript:void(0)' }
    ]
  })
  assert.equal(data.htmlUrl, CONTRIBUTORS_REPO_URL)
  assert.deepEqual(data.activeContributors, [])
  assert.equal(data.contributors.length, 1)
  assert.equal(data.contributors[0].htmlUrl, snapshot.contributors[0].htmlUrl)
  assert.equal(data.contributors[0].avatarUrl, '')
})
