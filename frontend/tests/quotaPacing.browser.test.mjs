import assert from 'node:assert/strict'
import test, { before, after } from 'node:test'
import path from 'node:path'
import { readFileSync } from 'node:fs'
import { quotaText } from '../src/locales/quotaPacing.ts'
import { dashboardFixture } from './dashboardFixture.mjs'

let fixture
before(async () => {
  fixture = await dashboardFixture(
    (src) => `
    import Forecast from ${src('components/QuotaForecast.tsx')};
    import Policy from ${src('components/QuotaPolicyPanel.tsx')};
    import Accounts, {OwnerAccess} from ${src('components/QuotaAccounts.tsx')};
    const h=React.createElement
    createRoot(document.getElementById('root')).render(
      h('div',{className:'p-4'},h(Forecast),h('div',{className:'flex flex-wrap gap-2'},
        h(Policy,{onSaved:s=>{window.applied=s}}),
        h(Accounts,{rows:window.rows,onOpenChange:v=>{window.live=v}}),
        h(OwnerAccess)))
    );`,
  )
})
after(async () => {
  await fixture?.browser.close()
})

const button = (el, name) => el.getByRole('button', { name, exact: true })
const time = (h) => new Date(Date.now() + 3600000 * h).toISOString()
const policy = {
  version: 3,
  quota_mode: 'observe',
  refresh_preflight: false,
  refresh_replay: false,
  short_target: 0.9,
  long_target: 0.85,
  reserve: 0.01,
  burst: 2,
  sample_ttl_seconds: 300,
  queue_seconds: 30,
  planner_enabled: true,
  horizon_hours: 168,
  recalc_minutes: 10,
  stress_scenarios: ['traffic', 'cost', 'outage'],
  fallback: 'early_reset',
  subjects: ['scope-demo'],
}
const instances = [{ instance_id: 'instance-demo', version: 3, capability: 1, last_seen: time(0) }]
function snapshot() {
  const hours = Array.from({ length: 168 }, (_, i) => {
    const demand = 30 + Math.round(12 * Math.sin((i * Math.PI) / 12)),
      gap = i % 23 < 4 ? 4 : 0
    return { at: time(i), demand, gap, sent: demand - gap, arrivals: demand }
  })
  const forecast = {
    active: true,
    version: 13,
    policy_version: 3,
    fallback: 'weighted',
    as_of: time(0),
    expires_at: time(1),
    k: 9,
    early_ratio: 0.65,
    hours,
    resets: [
      { at: time(0.5), window: '5h' },
      { at: time(72), window: '7d' },
    ],
    last_error: { Start: time(-2), End: time(-1), Actual: 28, Forecast: 26, Delta: 2 },
    stress: [{ K: 9, Nominal: 124, Traffic: 130, Cost: 140, Outage: 161 }],
    stress_enabled: ['traffic', 'cost'],
  }
  const w = {
    dimension: '5h',
    source: 'ledger',
    threshold_source: 'account',
    stale: false,
    used: 72.4,
    pending: 1,
    remaining: 16.6,
    credit: 0.2,
    target: 90,
    age_sec: 40,
    cost: 0.5,
    pace: 2,
    fast: 3.1,
    slow: 2.7,
    hit: time(2),
    reset: time(3),
    early_minutes: 60,
    last_observed_residual: null,
  }
  const rows = [
    {
      id: 42,
      quota: {
        as_of: time(0),
        version: 3,
        subject: 'scope-demo',
        reason: 'short_credit',
        bottleneck: '5h',
        windows: [
          w,
          {
            ...w,
            dimension: '7d',
            stale: true,
            age_sec: 800,
            used: null,
            target: 85,
            pending: null,
            remaining: null,
            credit: null,
            hit: null,
            reset: null,
            early_minutes: null,
          },
        ],
        next: time(0.2),
        weight: 0.5,
        concurrency: 1,
        pending_age_sec: 5,
      },
    },
  ]
  const decision = {
    at: time(0),
    account_id: 42,
    stage: 'admission',
    source: 'ledger',
    reason: 'short_credit',
    secondary: 'concurrency',
    upstream: false,
    wait_ms: 1500,
    action: 'wait',
    turn: 'turn-demo',
    attempt: 'attempt-demo',
    policy_version: 3,
    route_version: 7,
  }
  const decisions = {
    as_of: time(0),
    policy_version: 3,
    total: 26,
    metrics: {
      coalesced_ratio: 0.65,
      waiters: 32,
      oauth_calls: 12,
      queue_p95_upper_ms: 1500,
      activity: { sent: 102, success: 100, timeout: 1, unknown: 1 },
      channels: { codex: { p95_ms: 200, success_ratio: 0.99, samples: 102 } },
    },
    decisions: [
      decision,
      {
        ...decision,
        upstream: true,
        reason: 'rate_limited',
        wait_ms: null,
        action: 'reject',
        secondary: null,
      },
    ],
  }
  return { rows, forecast, decisions }
}

async function visit(ctx, lang = 'en', width = 375, options = {}) {
  const t = quotaText(lang)
  const page = await fixture.browser.newPage({
    viewport: { width, height: 900 },
    timezoneId: 'Asia/Shanghai',
  })
  const { rows, forecast, decisions } = snapshot()
  if (options.clock) {
    await page.clock.install()
    forecast.expires_at = time(0.001)
    rows[0].quota.windows[0].valid_until = time(0.001)
  }
  const writes = [],
    errors = []
  page.setDefaultTimeout(5000)
  page.on('pageerror', (e) => errors.push(e.message))
  page.on('dialog', (dialog) => dialog.accept())
  ctx.after(async () => {
    await page.close()
    assert.deepEqual(errors, [])
  })
  await page.route('**/*', (r) => {
    const u = new URL(r.request().url())
    if (u.origin !== 'http://quota.test') return r.abort()
    if (u.pathname === '/')
      return r.fulfill({
        contentType: 'text/html',
        body: '<!doctype html><html lang="' + lang + '"><body><div id="root"></div></body></html>',
      })
    if (u.pathname === '/api/admin/quota/policy') {
      if (options.denyPolicy) return r.fulfill({ status: 403, json: { error: 'sensitive-fixture' } })
      if (r.request().method() === 'PUT') {
        writes.push(r.request().postDataJSON())
        if (writes.length === 1) return r.fulfill({ status: 409, json: { error: 'sensitive-fixture' } })
      }
      const version = 3 + writes.length
      const updated =
        writes.length > 1 ? writes.at(-1) : { scheduler_mode: 'round_robin', quota_policy: policy }
      return r.fulfill({
        json: {
          ...updated,
          quota_policy: { ...updated.quota_policy, version },
          applied_version: version,
          instances,
        },
      })
    }
    if (u.pathname === '/api/admin/quota/forecast' && u.search === '?hours=168') {
      if (options.planVersion) forecast.version = options.planVersion
      if (options.denied) return r.fulfill({ status: 403, json: { error: 'sensitive-fixture' } })
      return r.fulfill({ json: options.expired ? { ...forecast, expires_at: time(-1) } : forecast })
    }
    if (u.pathname === '/api/admin/quota/decisions' && u.searchParams.get('limit') === '25') {
      if (options.filtered)
        Object.assign(decisions.decisions[0], {
          action: 'eligible',
          stage: 'selection',
          reason: 'plan_cost',
          dimension: 'long',
          subject_policy_version: 22,
        })
      if (u.searchParams.get('offset') === '25')
        return r.fulfill({
          json: { ...decisions, decisions: [{ ...decisions.decisions[0], turn: 'last-turn' }] },
        })
      if (u.searchParams.get('offset') === '0') return r.fulfill({ json: decisions })
    }
    errors.push(u.pathname + u.search)
    return r.abort()
  })
  const { settings } = JSON.parse(
    readFileSync(new URL('../src/locales/' + lang + '.json', import.meta.url), 'utf8'),
  )
  await page.goto('http://quota.test/')
  await page.evaluate(
    ({ rows, settings }) => {
      window.rows = rows
      window.labels = { settings }
    },
    { rows, settings },
  )
  await page.addStyleTag({ content: fixture.css })
  await page.addScriptTag({ content: fixture.script })
  const dialog = page.getByRole('dialog')
  const open = (key) => button(page, t(key)).click()
  async function check(view, element) {
    const sizes = await element.evaluate((e) => [
      e.scrollWidth,
      e.clientWidth,
      document.documentElement.scrollWidth,
      innerWidth,
    ])
    assert.ok(sizes[0] <= sizes[1] + 1 && sizes[2] <= sizes[3] + 1, view + ' ' + lang + ' ' + sizes)
    assert.doesNotMatch(await element.innerText(), /settings\.scheduler|NaN|undefined|sensitive-fixture/)
    if (process.env.QUOTA_SCREENSHOTS)
      await page.screenshot({
        path: path.join(process.env.QUOTA_SCREENSHOTS, view + '-' + lang + '-' + width + '.png'),
        animations: 'disabled',
      })
  }
  return { page, dialog, t, open, check, writes }
}

for (const lang of ['zh', 'zh-TW', 'en', 'ja'])
  for (const width of [375, 1440]) {
    test('quota panels · ' + lang + ' · ' + width, async (ctx) => {
      const { page, dialog, t, open, check } = await visit(ctx, lang, width)
      await open('policy')
      await dialog.getByText('instance-demo').waitFor()
      assert.equal(await dialog.getByLabel(t('short_target')).inputValue(), '90')
      assert.equal(await dialog.getByLabel(t('long_target')).inputValue(), '85')
      await check('policy', dialog)
      await page.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      await open('live')
      await dialog.getByText('#42').waitFor()
      await dialog.getByText(t('stale_sample')).waitFor()
      assert.equal(await page.evaluate(() => window.live), true)
      await check('live', dialog)
      await page.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      assert.equal(await page.evaluate(() => window.live), false)
      await open('forecast')
      const slider = page.getByRole('slider')
      await slider.waitFor()
      assert.equal(await slider.getAttribute('max'), '167')
      await check('forecast', page.locator('section'))
      await slider.press('End')
      assert.equal(await slider.inputValue(), '167')
      await page.getByText(t('details'), { exact: true }).click()
      assert.equal(await page.locator('details[open] tbody tr').count(), 168)
      await page.getByText(t('details'), { exact: true }).click()
      await page.getByText(t('compare'), { exact: true }).click()
      assert.deepEqual(await page.locator('details[open] tbody td').allTextContents(), [
        '9',
        '124',
        '130',
        '140',
        '—',
      ])
      await open('decisions')
      await page.getByText('65%').waitFor()
      assert.equal(await page.getByText(t('short_credit'), { exact: true }).count(), 1)
      await check('decisions', page.locator('section'))
      await button(page, '+25').click()
      await page.getByText('last-turn').waitFor()
      assert.equal(await button(page, '+25').isDisabled(), true)
    })
  }

test('policy validation, conflict refresh and explicit retry retain version semantics', async (ctx) => {
  const { page, dialog, t, open, writes } = await visit(ctx)
  await open('policy')
  await dialog.getByText('instance-demo').waitFor()
  const queue = dialog.getByLabel(t('queue_seconds'))
  await queue.fill('31')
  await button(dialog, t('apply')).click()
  await dialog.getByRole('status').getByText(t('invalid')).waitFor()
  assert.equal(writes.length, 0)
  await queue.fill('30')
  await dialog.getByLabel(t('short_target')).fill('89.1')
  await button(dialog, t('apply')).click()
  await dialog.getByText(t('conflict')).waitFor()
  await dialog.getByText('instance-demo').waitFor()
  assert.equal(writes[0].quota_policy.short_target, 0.891)
  assert.equal(writes[0].quota_policy.version, 3)
  assert.equal(await dialog.getByLabel(t('short_target')).inputValue(), '90')
  assert.equal(await page.evaluate(() => window.applied), undefined)
  await dialog.getByLabel(t('quota_mode'), { exact: true }).click()
  await page.getByRole('option', { name: t('enforce'), exact: true }).click()
  await button(dialog, t('apply')).click()
  await dialog.getByText(t('saved')).waitFor()
  assert.equal(writes[1].scheduler_mode, 'quota_paced')
  assert.equal(writes[1].quota_policy.version, 4)
  assert.equal(await page.evaluate(() => window.applied.applied_version), 5)
})

test('instance version alone cannot represent a current heartbeat', async (ctx) => {
  const { dialog, page, t, open } = await visit(ctx, 'en', 375, { clock: true })
  await open('policy')
  await dialog.getByText('instance-demo').waitFor()
  await page.clock.fastForward(50000)
  await dialog.getByText(t('staleHeartbeat'), { exact: false }).waitFor()
  assert.equal(await dialog.getByLabel(t('short_target')).inputValue(), '90')
})

test('reloading a forbidden policy clears prior values and cannot save', async (ctx) => {
  const options = {}
  const { dialog, t, open, writes } = await visit(ctx, 'en', 375, options)
  await open('policy')
  await dialog.getByText('instance-demo').waitFor()
  options.denyPolicy = true
  await button(dialog, t('reload')).click()
  await dialog.getByText(t('failed')).waitFor()
  assert.equal(await dialog.getByText('instance-demo').count(), 0)
  assert.ok(await button(dialog, t('apply')).isDisabled())
  assert.equal(writes.length, 0)
})

test('open forecast and live panels retire estimates at their own deadlines', async (ctx) => {
  const { dialog, page, t, open } = await visit(ctx, 'en', 375, { clock: true })
  await open('forecast')
  await page.getByRole('slider').waitFor()
  await open('live')
  await dialog.getByText(/16\.6/).waitFor()
  await page.clock.fastForward(5000)
  await dialog.getByText(/16\.6/).waitFor({ state: 'hidden' })
  await page.keyboard.press('Escape')
  await page.getByText(new RegExp(t('plan_fallback'))).waitFor()
  assert.equal(await page.getByRole('slider').count(), 0)
})

test('older snapshots cannot reappear and decision fields have distinct labels', async (ctx) => {
  const options = { filtered: true }
  const { page, open, t } = await visit(ctx, 'en', 375, options)
  await open('forecast')
  await page.getByRole('slider').waitFor()
  await open('decisions')
  for (const s of [t('plan_cost'), t('eligible'), t('long'), t('subjectVersion') + ' · 22'])
    await page.getByText(s, { exact: false }).first().waitFor()
  options.planVersion = 12
  await open('forecast')
  await page.getByRole('alert').waitFor()
  assert.equal(await page.getByRole('slider').count(), 0)
})

for (const failure of ['expired', 'denied']) {
  test('forecast hides unavailable data · ' + failure, async (ctx) => {
    const { page, open, t } = await visit(ctx, 'en', 375, { [failure]: true })
    await open('forecast')
    await page.getByText(t(failure === 'expired' ? 'plan_fallback' : 'failed')).waitFor()
    assert.equal(await page.getByRole('slider').count(), 0)
    assert.doesNotMatch(await page.locator('body').innerText(), /sensitive-fixture/)
  })
}

test('personal access instructions do not accept or load credentials', async (ctx) => {
  const { open, dialog, writes } = await visit(ctx)
  await open('personal')
  await dialog.getByText('personal_oauth dashboard').waitFor()
  assert.equal(await dialog.locator('input,textarea').count(), 0)
  assert.equal(await dialog.getByRole('link').getAttribute('rel'), 'noreferrer')
  assert.equal(writes.length, 0)
})
