// Adaptive gauge scale steps (Mbps), like Ookla: pick the smallest step that
// covers the peak speed with ~20% headroom. Only grows during a run because
// the caller resets the peak at the start of each run.
export function gaugeScaleMax(peakMbps: number): number {
  const steps = [5, 10, 25, 50, 100, 200, 500, 1000, 2000, 5000, 10000]
  const need = Math.max(0, peakMbps) * 1.2
  return steps.find(step => step >= need) ?? 10000
}
