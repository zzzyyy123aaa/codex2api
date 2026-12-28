import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mergeAccountLiveState } from './accountLiveState.ts'
import { asNumber, localTime, validatePolicy, fraction, ratio, pct } from './quotaPacing.ts'
import { quotaText, quotaLabels } from '../locales/quotaPacing.ts'

const base = {
  quota_mode: 'off',
  short_target: 0.9,
  long_target: 0.85,
  reserve: 0.01,
  burst: 2,
  sample_ttl_seconds: 120,
  queue_seconds: 30,
  horizon_hours: 168,
  recalc_minutes: 10,
  fallback: 'weighted',
  subjects: [],
  stress_scenarios: ['outage', 'traffic', 'cost'],
}
test('policy units preserve fractions, debt and unknown states', () => {
  for (const n of [90, 85, 0.0025, 1, 0, 100]) assert.equal(pct(fraction(n)), n)
  assert.equal(asNumber(-2.4151), '-2.42')
  assert.equal(asNumber(0), '0')
  for (const n of [undefined, null, NaN, Infinity]) assert.equal(asNumber(n), '—')
  assert.equal(ratio(null), '—')
  assert.equal(ratio(0.85), '85%')
  assert.equal(localTime('invalid'), '—')
})
test('only compatible modes and integral bounds can be submitted', () => {
  const enforce = { ...base, quota_mode: 'enforce', subjects: ['s1'] }
  for (const m of ['round_robin', 'remaining_quota', 'reset_5h_first', 'fill_first']) {
    assert.equal(validatePolicy(base, m), '')
    assert.equal(validatePolicy({ ...base, quota_mode: 'observe', planner_enabled: true }, m), '')
    assert.equal(validatePolicy(enforce, m), 'quota_mode')
  }
  assert.equal(validatePolicy(base, 'quota_paced'), 'quota_mode')
  assert.equal(validatePolicy(enforce, 'quota_paced'), '')
  assert.equal(validatePolicy({ ...base, planner_enabled: true }, 'fill_first'), 'planner_enabled')
  for (const [k, v] of Object.entries({
    short_target: 90,
    long_target: 0,
    reserve: 0.85,
    burst: 0,
    queue_seconds: 31,
    horizon_hours: 169,
    sample_ttl_seconds: 0.5,
    recalc_minutes: 21,
    fallback: '',
    subjects: ['s', 's'],
    stress_scenarios: ['bad'],
  })) {
    assert.equal(validatePolicy({ ...enforce, [k]: v }, 'quota_paced'), k)
  }
  assert.equal(validatePolicy({ ...enforce, subjects: [] }, 'quota_paced'), 'subjects')
})
test('stale version or snapshot cannot roll back live metadata and legacy polls keep quota', () => {
  const quota = {
    version: 9,
    as_of: '2026-01-02T12:00:00Z',
    reason: 'credit_wait',
  }
  const rows = [{ id: 12, quota, active_requests: 2 }, { id: 33 }]
  const poll = (patch) =>
    mergeAccountLiveState(rows, {
      accounts: { 12: { active_requests: 1, ...patch } },
    })
  for (const stale of [
    { ...quota, as_of: 'invalid' },
    { ...quota, version: -1 },
    { ...quota, version: 8, as_of: '2026-01-03T12:00:00Z' },
    quota,
    { ...quota, as_of: '2026-01-02T11:00:00Z' },
  ]) {
    assert.equal(poll({ quota: stale }), rows)
  }
  assert.equal(poll({})[0].quota, quota)
  assert.equal(mergeAccountLiveState(rows, { accounts: {} }, true)[0].quota, undefined)
  assert.equal(
    mergeAccountLiveState(rows, { accounts: { 12: { active_requests: 3 } } }, true)[0].quota,
    undefined,
  )
  assert.equal(poll({})[0].active_requests, 1)
  for (const fresh of [
    { ...quota, version: 10, as_of: '2026-01-02T11:59:59Z' },
    { ...quota, as_of: '2026-01-02T12:00:01Z' },
  ]) {
    const result = poll({ quota: fresh })
    assert.equal(result[0].quota, fresh)
    assert.equal(result[1], rows[1])
  }
})
test('each dashboard key has four translations and unknown codes remain data', () => {
  for (const [k, words] of Object.entries(quotaLabels)) {
    for (const [i, lang] of ['zh', 'zh-TW', 'en', 'ja'].entries()) {
      assert.ok(words[i].trim(), k)
      assert.equal(quotaText(lang)(k), words[i])
    }
  }
  assert.equal(quotaText('en')('__proto__'), '__proto__')
})
