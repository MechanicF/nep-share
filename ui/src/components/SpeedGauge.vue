<!-- Speedtest-style gauge (Ookla-like): a hand-written SVG 270° arc + needle
  + big centre number. The parent feeds the live Mbps through `value`; the
  gauge smooths the needle/number with requestAnimationFrame while a run is
  in progress and snaps to the final value when the run ends. No chart lib. -->
<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'

const props = defineProps<{
  /** Live Mbps from the download progress callback. */
  value: number
  /** Scale max (from gaugeScaleMax). */
  max: number
  running: boolean
  nodeName: string
  ispLabel: string
  status: 'idle' | 'running' | 'done' | 'error'
  /** Extra line under the node name, e.g. "TTFB 42ms · 已拉取 8.0 MB". */
  footer: string
}>()

// SVG geometry: 270° arc, start 135° (down-left), sweep clockwise through
// the top to 45° (down-right). y grows downwards, so a positive angle is
// clockwise.
const CX = 100
const CY = 105
const R = 72
const START = 135
const SWEEP = 270

function polar(angleDeg: number, r: number): { x: number; y: number } {
  const rad = (angleDeg * Math.PI) / 180
  return { x: CX + r * Math.cos(rad), y: CY + r * Math.sin(rad) }
}
function pt(p: { x: number; y: number }): string {
  return `${p.x.toFixed(2)} ${p.y.toFixed(2)}`
}
const startPt = polar(START, R)
const endPt = polar(START + SWEEP, R)
const trackPath = `M ${pt(startPt)} A ${R} ${R} 0 1 1 ${pt(endPt)}`

// Smoothed display value: eases toward `value` on rAF while running, snaps
// to the final value when the run ends (and on mount when idle).
const displayed = ref(0)
let target = 0
let raf = 0
function stopRaf() {
  if (raf) {
    cancelAnimationFrame(raf)
    raf = 0
  }
}
function animate() {
  const diff = target - displayed.value
  if (Math.abs(diff) < 0.05) {
    displayed.value = target
    raf = 0
    return
  }
  displayed.value += diff * 0.18
  raf = requestAnimationFrame(animate)
}
watch(
  () => props.value,
  v => {
    target = Math.max(0, v)
    if (props.running) {
      if (!raf) raf = requestAnimationFrame(animate)
    } else {
      stopRaf()
      displayed.value = target
    }
  },
  { immediate: true },
)
watch(
  () => props.running,
  running => {
    if (!running) {
      stopRaf()
      target = Math.max(0, props.value)
      displayed.value = target
    }
  },
)
onUnmounted(stopRaf)

const frac = computed(() => {
  if (props.max <= 0) return 0
  return Math.min(1, Math.max(0, displayed.value / props.max))
})
const angle = computed(() => START + frac.value * SWEEP)
const progressPath = computed(() => {
  if (frac.value <= 0) return ''
  const end = polar(angle.value, R)
  const large = frac.value > 2 / 3 ? 1 : 0
  return `M ${pt(startPt)} A ${R} ${R} 0 ${large} 1 ${pt(end)}`
})
const needleEnd = computed(() => polar(angle.value, 56))
const majorTicks = [0, 0.25, 0.5, 0.75, 1]
const minorTicks = [0.1, 0.2, 0.3, 0.4, 0.6, 0.7, 0.8, 0.9]
function tickPoint(f: number, r: number) {
  return polar(START + f * SWEEP, r)
}
function tickLabel(f: number): string {
  const v = props.max * f
  return String(Number(v.toFixed(v < 10 ? 1 : 0)))
}
const displayText = computed(() => displayed.value.toFixed(1))
const centerNote = computed(() => {
  if (props.status === 'error') return '测速失败'
  if (props.status === 'done') return '测速完成'
  if (props.running) return '测速中'
  return '待测速'
})
</script>

<template>
  <div class="gauge">
    <svg viewBox="0 0 200 200" class="gauge-svg" role="img" :aria-label="`当前速度 ${displayText} Mbps`">
      <path :d="trackPath" class="track" />
      <path v-if="progressPath" :d="progressPath" class="progress" />
      <g v-for="f in minorTicks" :key="'m' + f">
        <line
          :x1="tickPoint(f, 82).x" :y1="tickPoint(f, 82).y"
          :x2="tickPoint(f, 87).x" :y2="tickPoint(f, 87).y"
          class="tick minor"
        />
      </g>
      <g v-for="f in majorTicks" :key="'M' + f">
        <line
          :x1="tickPoint(f, 79).x" :y1="tickPoint(f, 79).y"
          :x2="tickPoint(f, 87).x" :y2="tickPoint(f, 87).y"
          class="tick major"
        />
        <text :x="tickPoint(f, 99).x" :y="tickPoint(f, 99).y" class="tick-label">{{ tickLabel(f) }}</text>
      </g>
      <line :x1="CX" :y1="CY" :x2="needleEnd.x" :y2="needleEnd.y" class="needle" />
      <circle :cx="CX" :cy="CY" r="5" class="hub" />
      <text :x="CX" :y="CY + 33" class="big-num">{{ displayText }}</text>
      <text :x="CX" :y="CY + 51" class="unit">Mbps</text>
    </svg>
    <div class="gauge-meta">
      <div class="node">
        {{ nodeName }}<span v-if="ispLabel" class="isp">{{ ispLabel }}</span>
      </div>
      <div class="note">
        {{ centerNote }}<span v-if="footer" class="footer"> · {{ footer }}</span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.gauge {
  display: flex;
  flex-direction: column;
  align-items: center;
  padding: 8px 0 2px;
}
.gauge-svg {
  width: min(280px, 72vw);
  height: auto;
  display: block;
}
.track {
  fill: none;
  stroke: var(--border-strong);
  stroke-width: 10;
  stroke-linecap: round;
}
.progress {
  fill: none;
  stroke: var(--accent);
  stroke-width: 10;
  stroke-linecap: round;
}
.tick {
  stroke: var(--text-3);
  stroke-linecap: round;
}
.tick.minor { stroke-width: 1; }
.tick.major { stroke-width: 1.6; }
.tick-label {
  fill: var(--text-3);
  font-size: 9px;
  text-anchor: middle;
  dominant-baseline: central;
  font-variant-numeric: tabular-nums;
}
.needle {
  stroke: var(--accent);
  stroke-width: 2.5;
  stroke-linecap: round;
}
.hub { fill: var(--accent); }
.big-num {
  fill: var(--text);
  font-size: 30px;
  font-weight: 700;
  text-anchor: middle;
  font-variant-numeric: tabular-nums;
}
.unit {
  fill: var(--text-2);
  font-size: 11px;
  text-anchor: middle;
}
.gauge-meta {
  margin-top: 2px;
  text-align: center;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.node {
  font-size: 14px;
  font-weight: 600;
  color: var(--text);
}
.isp {
  margin-left: 8px;
  font-size: 12px;
  font-weight: 500;
  color: var(--text-2);
}
.note {
  font-size: 12.5px;
  color: var(--text-2);
}
.footer { color: var(--text-2); }
</style>
