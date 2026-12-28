import type { QuotaPolicy } from '../types'
export const pct = (n: number) => Number((n * 100).toFixed(8))
export const fraction = (n: number) => Number((n / 100).toFixed(10))
export const asNumber = (n: number | null | undefined, digits = 2) =>
  n == null || !Number.isFinite(n) ? '—' : String(Number(n.toFixed(digits)))
export const ratio = (n: number | null | undefined) =>
  n == null ? '—' : asNumber(100 * n) + '%'
export function validatePolicy(p: QuotaPolicy, mode: string) {
  const band = (n: number, a: number, b: number) =>
    Number.isInteger(n) && n >= a && n <= b
  if (
    !['off', 'observe', 'enforce'].includes(p.quota_mode) ||
    !(p.quota_mode === 'enforce'
      ? mode === 'quota_paced'
      : [
          'round_robin',
          'remaining_quota',
          'reset_5h_first',
          'fill_first',
        ].includes(mode))
  )
    return 'quota_mode'
  if (p.planner_enabled && p.quota_mode === 'off') return 'planner_enabled'
  for (const key of ['short_target', 'long_target'] as const)
    if (!(p[key] >= 1e-8 && p[key] <= 1)) return key
  if (!(p.reserve >= 0 && p.reserve < Math.min(p.short_target, p.long_target)))
    return 'reserve'
  if (!band(p.burst, 1, 100)) return 'burst'
  if (!band(p.sample_ttl_seconds, 1, 3600)) return 'sample_ttl_seconds'
  if (!band(p.queue_seconds, 1, 30)) return 'queue_seconds'
  if (!band(p.horizon_hours, 1, 168)) return 'horizon_hours'
  if (!band(p.recalc_minutes, 1, 20)) return 'recalc_minutes'
  if (
    !p.stress_scenarios.length ||
    new Set(p.stress_scenarios).size !== p.stress_scenarios.length ||
    p.stress_scenarios.some((k) => !['traffic', 'cost', 'outage'].includes(k))
  )
    return 'stress_scenarios'
  if (!['early_reset', 'weighted'].includes(p.fallback)) return 'fallback'
  if (
    (!p.subjects.length && p.quota_mode === 'enforce') ||
    p.subjects.length > 1000 ||
    new Set(p.subjects).size !== p.subjects.length ||
    p.subjects.some((s) => !s || s !== s.trim())
  )
    return 'subjects'
  return ''
}
export const localTime = (value?: string | null, language = 'zh') =>
  !value || !Number.isFinite(Date.parse(value))
    ? '—'
    : new Date(value).toLocaleString(language, {
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        hour12: false,
      })
