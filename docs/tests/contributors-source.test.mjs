import assert from 'node:assert/strict'
import { mkdtemp, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import loader from '../contributors.data.js'
import { emptyContributorsData, fetchContributors } from '../.vitepress/contributors-source.js'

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
  t.mock.method(globalThis, 'fetch', async () => Response.json(snapshot))
  const data = await loader.load()
  assert.equal(data.live, true)
  assert.deepEqual(data.stats, snapshot.stats)
  assert.equal(data.generatedAt, snapshot.generatedAt)
  assert.equal(data.activeContributors[0].login, 'alice')
  assert.equal(data.contributors[0].login, 'bob')
})

test('a failed build fetch leaves the browser able to retry', async (t) => {
  configureBuild(t)
  t.mock.method(console, 'warn', () => {})
  t.mock.method(globalThis, 'fetch', async () => new Response(null, { status: 503 }))
  assert.deepEqual(await loader.load(), { ...emptyContributorsData(), live: true })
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

test('empty or malformed responses cannot replace a valid snapshot', async (t) => {
  let payload
  t.mock.method(globalThis, 'fetch', async () => Response.json(payload))
  for (const invalid of [
    { generatedAt: 'invalid' },
    { contributors: [null], activeContributors: [] },
    { stats: {} },
    { stats: { ...snapshot.stats, contributors: 0 } }
  ]) {
    payload = { ...snapshot, ...invalid }
    await assert.rejects(fetchContributors(), /Invalid contributor/)
  }
})
