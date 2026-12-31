<script setup>
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'

const TARGET_URL = 'https://github.com/TencentCloud/CubeSandbox'
const REDIRECT_DELAY_MS = 1000

const isZh = ref(false)
const returned = ref(false)
const progress = ref(0)

let rafId = null
let timeoutId = null
let startedAt = 0

const copy = computed(() => isZh.value
  ? {
      title: returned.value ? '已前往 GitHub' : '正在前往 GitHub',
      button: '立即前往 GitHub',
      ariaProgress: '跳转进度'
    }
  : {
      title: returned.value ? 'Back from GitHub' : 'Heading to GitHub',
      button: 'Open GitHub Now',
      ariaProgress: 'Redirect progress'
    }
)

function clearTimers() {
  if (rafId !== null) {
    cancelAnimationFrame(rafId)
    rafId = null
  }
  if (timeoutId !== null) {
    clearTimeout(timeoutId)
    timeoutId = null
  }
}

function navigateToTarget() {
  clearTimers()
  if (typeof window === 'undefined') return
  // Use replace() so pressing Back on GitHub skips this redirect page.
  window.location.replace(TARGET_URL)
}

function tick() {
  const elapsed = performance.now() - startedAt
  const ratio = Math.min(1, elapsed / REDIRECT_DELAY_MS)
  progress.value = ratio

  if (ratio >= 1) {
    navigateToTarget()
    return
  }
  rafId = requestAnimationFrame(tick)
}

function startRedirect() {
  clearTimers()
  returned.value = false
  progress.value = 0
  startedAt = performance.now()
  rafId = requestAnimationFrame(tick)
  // Fallback timer ensures redirect still fires if rAF is throttled in background tabs.
  timeoutId = setTimeout(navigateToTarget, REDIRECT_DELAY_MS + 60)
}

function handlePageShow(event) {
  if (event.persisted) {
    clearTimers()
    returned.value = true
    progress.value = 1
  }
}

onMounted(() => {
  const lang = navigator.languages?.[0] || navigator.language || ''
  isZh.value = /^zh\b/i.test(lang)
  window.addEventListener('pageshow', handlePageShow)
  // Delay navigation so externally injected tracking plugins can execute and report
  // without mutating window.location.search, hash, or document.referrer.
  startRedirect()
})

onBeforeUnmount(() => {
  clearTimers()
  if (typeof window !== 'undefined') {
    window.removeEventListener('pageshow', handlePageShow)
  }
})
</script>

<template>
  <main class="ghr-page">
    <div class="ghr-backdrop" aria-hidden="true">
      <div class="ghr-grid" />
      <div class="ghr-aura" />
    </div>

    <section class="ghr-center" aria-live="polite">
      <div class="ghr-stage" aria-hidden="true">
        <div class="ghr-node ghr-node--cube">
          <div class="ghr-node-ring" />
          <svg
            class="ghr-cube-svg"
            xmlns="http://www.w3.org/2000/svg"
            viewBox="2300 780 1790 2260"
          >
            <g>
              <polygon fill="#4573b0" points="3198.9 1077.1 3198.9 1419.4 2943.3 1283.1 2943.3 940.8 3071.1 1008.9 3194.8 1074.9 3198.9 1077.1" />
              <polygon fill="#283b5c" points="3454.5 940.8 3454.5 1283.1 3198.9 1419.4 3198.9 1077.1 3203 1074.9 3326.7 1008.9 3454.5 940.8" />
              <polygon fill="#5d99d4" points="3454.5 940.8 3326.7 1008.9 3203 1074.9 3198.9 1077.1 3194.8 1074.9 3071.1 1008.9 2943.3 940.8 3198.9 804.5 3454.5 940.8" />
              <path fill="#528cc7" d="M2721,1674.2v562.5l-188.6-100.6-213.2-113.7v-901.4l213.2,113.7v339l188.6,100.5Z" />
              <path fill="#4573af" d="M3198.9,2491.5v526.9h-4.7l2.4-1.3-480.3-256.1c-244.4-130.3-397-384.7-397-661.6v-77l213.3,113.7,188.5,100.5,24.7,13.2,453.2,241.7h0Z" />
              <g fill="#283b5c">
                <path d="M2745.7,1121v339l-162.8,86.8-50.5,26.9v-339l213.3-113.7Z" />
                <path d="M4073.8,1462.5v562.5l-213.2,113.7-183.8,98v-562.5l183.8-98,55.2-29.4,42.6-22.7,43.5-23.2,71.9-38.4Z" />
                <path d="M4073.9,1121v341.5l-213.3,113.7v-341.5l213.3-113.7Z" />
                <path d="M3676.8,2236.7v524.4l-477.9,254.8v-524.4l448.4-239.1,29.5-15.7Z" />
                <path d="M4073.8,2025v74.5c0,276.9-152.6,531.3-397,661.6s0-524.4,0-524.4l183.8-98,213.3-113.7h-.1Z" />
              </g>
              <path fill="#5d99d4" d="M2745.7,1121l-213.3,113.7-213.2-113.7,213.2-113.7,213.3,113.7Z" />
              <path fill="#5d99d4" d="M4073.9,1121l-213.3,113.7-213.3-113.7,213.3-113.7,213.3,113.7Z" />
              <path fill="#619cd4" d="M3676.8,1674.2l-29.5,15.7-448.4,239.2-453.2-241.7-24.7-13.2,24.7-13.1,214.3-114.3,162.8-86.8,76.1-40.6,76.1,40.6,162.8,86.8,209.5,111.7,29.5,15.7Z" />
              <path fill="#4573b0" d="M3860.6,1234.7v341.5l-50.5-29.4-162.8-86.8v-339l213.3,113.7Z" />
              <path fill="#39619b" d="M3860.6,1576.2l-183.8,98-29.5-15.7-209.5-111.7-162.8-86.8-76.1-40.6,255.6-136.3v-27.7l192.8,102.8v101.8l162.8,86.8,50.5,29.4Z" />
              <path fill="#39619b" d="M3198.9,1419.4l-76.1,40.6-162.8,86.8-214.3,114.3-24.7,13.1-188.6-100.5,50.5-26.9,162.8-86.8v-99.2l197.6-105.4v27.7l255.6,136.3Z" />
              <path fill="#283b5c" d="M3676.8,1674.2v562.5l-29.5,15.7-448.4,239.1v-562.4l448.4-239.2,29.5-15.7Z" />
              <path fill="#487ab5" d="M3198.9,1929.1v562.4l-453.2-241.6-24.7-13.2v-562.5l24.7,13.2,453.2,241.7Z" />
              <path fill="#4f79ab" d="M3672.2,1674.2h9.3v1086.8h-9.3v-1086.8Z" />
              <path fill="#4f79ab" d="M3196.9,2485.4l874.7-467.1,4.4,8.2-874.7,467.1-4.4-8.2Z" />
            </g>
          </svg>
        </div>

        <div class="ghr-bridge">
          <div class="ghr-track" />
          <div class="ghr-track-fill" :style="{ transform: `scaleX(${progress})` }" />
          <span class="ghr-packet ghr-packet--1" />
          <span class="ghr-packet ghr-packet--2" />
          <svg class="ghr-chevron" viewBox="0 0 16 16" fill="none">
            <path d="M5.5 3.25L10.25 8L5.5 12.75" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" />
          </svg>
        </div>

        <div class="ghr-node ghr-node--github">
          <div class="ghr-node-ring ghr-node-ring--dest" />
          <svg class="ghr-github-svg" viewBox="0 0 24 24" fill="currentColor">
            <path d="M12 1.27a11 11 0 0 0-3.48 21.46c.55.09.73-.24.73-.53v-1.85c-3.03.66-3.67-1.45-3.67-1.45-.5-1.26-1.21-1.6-1.21-1.6-.99-.68.07-.66.07-.66 1.09.08 1.67 1.12 1.67 1.12.97 1.66 2.54 1.18 3.16.9.1-.7.38-1.18.69-1.45-2.42-.27-4.96-1.21-4.96-5.38 0-1.19.42-2.16 1.12-2.92-.11-.28-.49-1.39.11-2.89 0 0 .92-.29 3 1.12a10.42 10.42 0 0 1 5.46 0c2.08-1.41 3-1.12 3-1.12.6 1.5.22 2.61.11 2.89.7.76 1.12 1.73 1.12 2.92 0 4.18-2.55 5.1-4.98 5.37.39.34.74 1.01.74 2.03v3.01c0 .29.19.63.74.53A11 11 0 0 0 12 1.27Z" />
          </svg>
        </div>
      </div>

      <h1 class="ghr-title">{{ copy.title }}</h1>
      <p class="ghr-repo">TencentCloud/CubeSandbox</p>

      <div
        class="ghr-progress"
        role="progressbar"
        :aria-label="copy.ariaProgress"
        aria-valuemin="0"
        aria-valuemax="100"
        :aria-valuenow="Math.round(progress * 100)"
      >
        <div class="ghr-progress-bar" :style="{ transform: `scaleX(${progress})` }" />
      </div>

      <a
        :href="TARGET_URL"
        rel="noopener"
        class="ghr-btn"
        @click="clearTimers"
      >
        <span>{{ copy.button }}</span>
        <span class="ghr-btn-arrow" aria-hidden="true">→</span>
      </a>
    </section>
  </main>
</template>

<style scoped>
.ghr-page {
  --ghr-bg: #f8fafc;
  --ghr-tile-bg: #ffffff;
  --ghr-border: rgba(15, 23, 42, 0.1);
  --ghr-border-strong: rgba(15, 23, 42, 0.18);
  --ghr-grid-line: rgba(15, 23, 42, 0.05);
  --ghr-text-1: #0f172a;
  --ghr-text-2: #64748b;
  --ghr-brand: #3a5ccc;
  --ghr-brand-soft: #5d99d4;
  --ghr-brand-hover: #2f4eb3;
  --ghr-brand-border: rgba(58, 92, 204, 0.28);
  --ghr-aura: rgba(97, 156, 212, 0.2);

  position: relative;
  min-height: 100dvh;
  width: 100%;
  display: grid;
  place-items: center;
  padding: 24px;
  overflow: hidden;
  background: var(--ghr-bg);
  color: var(--ghr-text-1);
  font-family: var(--vp-font-family-base, -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif);
  -webkit-font-smoothing: antialiased;
  box-sizing: border-box;
}

.dark .ghr-page {
  --ghr-bg: #070a10;
  --ghr-tile-bg: #0e1420;
  --ghr-border: rgba(255, 255, 255, 0.09);
  --ghr-border-strong: rgba(255, 255, 255, 0.18);
  --ghr-grid-line: rgba(255, 255, 255, 0.048);
  --ghr-text-1: #f8fafc;
  --ghr-text-2: #94a3b8;
  --ghr-brand: #5b82f6;
  --ghr-brand-soft: #619cd4;
  --ghr-brand-hover: #7093fa;
  --ghr-brand-border: rgba(91, 130, 246, 0.34);
  --ghr-aura: rgba(62, 99, 221, 0.24);
}

.ghr-backdrop {
  position: absolute;
  inset: 0;
  pointer-events: none;
  z-index: 0;
}

.ghr-grid {
  position: absolute;
  inset: 0;
  background-image:
    linear-gradient(to right, var(--ghr-grid-line) 1px, transparent 1px),
    linear-gradient(to bottom, var(--ghr-grid-line) 1px, transparent 1px);
  background-size: 44px 44px;
  mask-image: radial-gradient(ellipse 64% 58% at 50% 50%, #000 24%, transparent 100%);
  -webkit-mask-image: radial-gradient(ellipse 64% 58% at 50% 50%, #000 24%, transparent 100%);
}

.ghr-aura {
  position: absolute;
  top: 50%;
  left: 50%;
  width: min(640px, 90vw);
  height: min(400px, 68vh);
  transform: translate(-50%, -50%);
  border-radius: 50%;
  background: radial-gradient(circle, var(--ghr-aura) 0%, transparent 66%);
  filter: blur(32px);
  animation: ghr-aura-breathe 4.4s ease-in-out infinite;
}

.ghr-center {
  position: relative;
  z-index: 1;
  width: 100%;
  max-width: 400px;
  display: flex;
  flex-direction: column;
  align-items: center;
  text-align: center;
  animation: ghr-enter 420ms cubic-bezier(0.16, 1, 0.3, 1) both;
}

/* Transfer stage */
.ghr-stage {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  margin-bottom: 36px;
}

.ghr-node {
  position: relative;
  width: 84px;
  height: 84px;
  flex-shrink: 0;
  display: grid;
  place-items: center;
  border-radius: 14px;
  background: var(--ghr-tile-bg);
  border: 1px solid var(--ghr-border);
  box-shadow: 0 12px 32px -14px rgba(15, 23, 42, 0.16);
}

.dark .ghr-node {
  box-shadow: 0 14px 36px -14px rgba(0, 0, 0, 0.7);
}

.ghr-node--cube {
  animation: ghr-float 3.2s ease-in-out infinite;
}

.ghr-node-ring {
  position: absolute;
  inset: -6px;
  border-radius: 18px;
  border: 1px solid var(--ghr-brand-border);
  opacity: 0;
  pointer-events: none;
  animation: ghr-ring-pulse 1s ease-out infinite;
}

.ghr-node-ring--dest {
  animation-delay: 0.5s;
}

.ghr-cube-svg {
  width: 46px;
  height: 56px;
  display: block;
}

.ghr-github-svg {
  width: 42px;
  height: 42px;
  color: var(--ghr-text-1);
  display: block;
}

.ghr-bridge {
  position: relative;
  flex: 1;
  max-width: 132px;
  min-width: 60px;
  height: 24px;
  display: flex;
  align-items: center;
  margin: 0 14px;
  overflow: hidden;
}

.ghr-track {
  position: absolute;
  left: 0;
  right: 10px;
  height: 1.5px;
  background-image: linear-gradient(to right, var(--ghr-border-strong) 55%, transparent 0);
  background-size: 8px 1.5px;
  background-repeat: repeat-x;
}

.ghr-track-fill {
  position: absolute;
  left: 0;
  right: 10px;
  height: 1.5px;
  background: linear-gradient(90deg, var(--ghr-brand-soft), var(--ghr-brand));
  transform-origin: left center;
  will-change: transform;
}

.ghr-packet {
  position: absolute;
  top: 50%;
  left: -26px;
  width: 26px;
  height: 3px;
  border-radius: 999px;
  background: linear-gradient(90deg, transparent, var(--ghr-brand-soft), var(--ghr-brand));
  box-shadow: 0 0 12px var(--ghr-brand-soft);
  transform: translateY(-50%);
  opacity: 0;
  pointer-events: none;
}

.ghr-packet--1 {
  animation: ghr-packet-flow 0.85s cubic-bezier(0.4, 0, 0.2, 1) infinite;
}

.ghr-packet--2 {
  animation: ghr-packet-flow 0.85s cubic-bezier(0.4, 0, 0.2, 1) 0.42s infinite;
}

.ghr-chevron {
  position: absolute;
  right: -2px;
  width: 14px;
  height: 14px;
  color: var(--ghr-brand);
}

/* Typography */
.ghr-title {
  margin: 0 0 8px;
  font-size: 26px;
  font-weight: 700;
  letter-spacing: -0.025em;
  line-height: 1.2;
  color: var(--ghr-text-1);
}

.ghr-repo {
  margin: 0 0 28px;
  font-family: var(--vp-font-family-mono, ui-monospace, SFMono-Regular, Menlo, monospace);
  font-size: 13px;
  font-weight: 500;
  letter-spacing: 0.01em;
  color: var(--ghr-text-2);
}

/* Slim progress rail */
.ghr-progress {
  position: relative;
  width: 220px;
  height: 2.5px;
  border-radius: 999px;
  background: var(--ghr-border);
  overflow: hidden;
  margin-bottom: 28px;
}

.ghr-progress-bar {
  position: absolute;
  inset: 0;
  background: linear-gradient(90deg, var(--ghr-brand-soft), var(--ghr-brand));
  transform-origin: left center;
  transform: scaleX(0);
  will-change: transform;
}

/* Single primary button */
.ghr-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  height: 42px;
  padding: 0 24px;
  border-radius: 6px;
  background: var(--ghr-brand);
  color: #ffffff;
  font-size: 14px;
  font-weight: 600;
  letter-spacing: 0.01em;
  text-decoration: none;
  box-shadow: 0 6px 18px -4px rgba(58, 92, 204, 0.42);
  transition: background-color 180ms ease, box-shadow 180ms ease, transform 120ms ease;
}

.ghr-btn:hover {
  background: var(--ghr-brand-hover);
  box-shadow: 0 10px 24px -5px rgba(58, 92, 204, 0.5);
}

.ghr-btn:active {
  transform: translateY(1px);
}

.ghr-btn:focus-visible {
  outline: 2px solid var(--ghr-brand);
  outline-offset: 3px;
}

.ghr-btn-arrow {
  font-family: var(--vp-font-family-mono, ui-monospace, SFMono-Regular, Menlo, monospace);
  transition: transform 180ms ease;
}

.ghr-btn:hover .ghr-btn-arrow {
  transform: translateX(3px);
}

@keyframes ghr-enter {
  from { transform: translateY(8px) scale(0.992); }
  to { transform: translateY(0) scale(1); }
}

@keyframes ghr-aura-breathe {
  0%, 100% { opacity: 0.72; transform: translate(-50%, -50%) scale(1); }
  50% { opacity: 1; transform: translate(-50%, -50%) scale(1.06); }
}

@keyframes ghr-float {
  0%, 100% { transform: translateY(0); }
  50% { transform: translateY(-4px); }
}

@keyframes ghr-ring-pulse {
  0% { opacity: 0.65; transform: scale(0.95); }
  100% { opacity: 0; transform: scale(1.16); }
}

@keyframes ghr-packet-flow {
  0% { opacity: 0; transform: translate(-4px, -50%); }
  18% { opacity: 1; }
  82% { opacity: 1; }
  100% { opacity: 0; transform: translate(156px, -50%); }
}

@media (max-width: 480px) {
  .ghr-node {
    width: 72px;
    height: 72px;
    border-radius: 12px;
  }
  .ghr-cube-svg {
    width: 38px;
    height: 46px;
  }
  .ghr-github-svg {
    width: 34px;
    height: 34px;
  }
  .ghr-bridge {
    margin: 0 10px;
  }
  .ghr-title {
    font-size: 22px;
  }
  .ghr-progress {
    width: 196px;
  }
}

@media (prefers-reduced-motion: reduce) {
  .ghr-center,
  .ghr-aura,
  .ghr-node--cube,
  .ghr-node-ring,
  .ghr-packet {
    animation: none !important;
  }
  .ghr-btn,
  .ghr-btn-arrow {
    transition: none !important;
  }
}
</style>
