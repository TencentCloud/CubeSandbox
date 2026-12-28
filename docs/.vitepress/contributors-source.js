import { safeHttpUrl } from './quality-status-source.js'

export const CONTRIBUTORS_JSON_URL =
  'https://raw.githubusercontent.com/Cube-Operation/cube-automations/refs/heads/master/data/contributors.json'

export const CONTRIBUTORS_REPO = 'tencentcloud/CubeSandbox'
export const CONTRIBUTORS_REPO_URL = 'https://github.com/tencentcloud/CubeSandbox'

export async function fetchContributors({ retryServerErrors = false } = {}) {
  const options = {
    headers: { Accept: 'application/json' },
    signal: AbortSignal.timeout(8000)
  }
  let response = await fetch(CONTRIBUTORS_JSON_URL, options)
  if (retryServerErrors && response.status >= 500) {
    // Keep the build retry within the original request deadline.
    await response.body?.cancel()
    await new Promise((resolve) => setTimeout(resolve, 500))
    response = await fetch(CONTRIBUTORS_JSON_URL, options)
  }
  if (!response.ok) throw new Error(`HTTP ${response.status}`)

  const data = normalizeContributors(await response.json())
  if (!isDisplayableSnapshot(data)) {
    throw new Error('Invalid contributor snapshot')
  }
  return data
}

function isDisplayableSnapshot(data) {
  return (
    hasContributors(data) &&
    typeof data.generatedAt === 'string' &&
    Number.isFinite(Date.parse(data.generatedAt))
  )
}

export function shouldReplaceSnapshot(current, fresh) {
  if (!isDisplayableSnapshot(fresh)) return false
  // Partial stats are useful on first load, but must not displace a saved snapshot.
  if (!isDisplayableSnapshot(current)) return true
  const stats = fresh.stats
  return (
    stats?.contributors > 0 &&
    stats.commits != null &&
    stats.stars != null &&
    Date.parse(fresh.generatedAt) > Date.parse(current.generatedAt)
  )
}

export function hasContributors(data) {
  return [data?.contributors, data?.activeContributors].some(
    (rows) => Array.isArray(rows) && rows.length > 0
  )
}

export function emptyContributorsData() {
  return {
    generatedAt: null,
    repo: CONTRIBUTORS_REPO,
    htmlUrl: CONTRIBUTORS_REPO_URL,
    stats: {
      contributors: 0,
      commits: 0,
      stars: 0
    },
    activeContributors: [],
    contributors: []
  }
}

function parseCount(value) {
  if (typeof value === 'string' && /^\d+$/.test(value.trim())) {
    value = Number(value)
  }
  return Number.isSafeInteger(value) && value >= 0 ? value : null
}

function normalizeRows(rows) {
  if (!Array.isArray(rows)) return []
  return rows
    .filter((row) => row?.login)
    .map((row) => ({
      login: String(row.login),
      htmlUrl: safeHttpUrl(row.htmlUrl),
      avatarUrl: safeHttpUrl(row.avatarUrl),
      contributions: parseCount(row.contributions) ?? 0
    }))
    .filter((row) => row.htmlUrl)
}

export function normalizeContributors(payload) {
  if (!Array.isArray(payload?.contributors)) return null
  const stats = payload.stats

  return {
    generatedAt: payload.generatedAt || null,
    repo: payload.repo || CONTRIBUTORS_REPO,
    htmlUrl: safeHttpUrl(payload.htmlUrl) || CONTRIBUTORS_REPO_URL,
    stats: {
      // A zero total contradicts a non-empty wall.
      contributors: parseCount(stats?.contributors) || null,
      commits: parseCount(stats?.commits),
      stars: parseCount(stats?.stars)
    },
    activeContributors: normalizeRows(payload.activeContributors),
    contributors: normalizeRows(payload.contributors)
  }
}
