import { readFile } from 'node:fs/promises'
import {
  emptyContributorsData,
  fetchContributors,
  normalizeContributors
} from './.vitepress/contributors-source.js'

export default {
  async load() {
    const localPath = process.env.CONTRIBUTORS_JSON_PATH
    if (localPath) {
      try {
        const normalized = normalizeContributors(
          JSON.parse(await readFile(localPath, 'utf8'))
        )
        if (normalized) return { ...normalized, live: false }
        console.warn(`[contributors] ${localPath} returned an unexpected payload`)
      } catch (error) {
        console.warn(`[contributors] failed to read ${localPath}:`, error)
      }
    }
    // Keep the wall usable when visitors cannot reach GitHub Raw.
    if (process.env.NODE_ENV === 'production') {
      try {
        return { ...await fetchContributors(), live: true }
      } catch (error) {
        console.warn('[contributors] snapshot unavailable, using browser fetch:', error)
      }
    }
    return { ...emptyContributorsData(), live: true }
  }
}
