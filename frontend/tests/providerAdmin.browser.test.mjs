import assert from 'node:assert/strict'
import test, { before, after } from 'node:test'
import path from 'node:path'
import { providerText } from '../src/locales/providerAdmin.ts'
import { dashboardFixture } from './dashboardFixture.mjs'

let browser, script, css
before(async () => {
  const fixture = await dashboardFixture(
    (src) => `
    import Dashboard from ${src('components/ResourceDashboard.tsx')};
    createRoot(document.getElementById('root')).render(React.createElement(Dashboard,{
      view:location.hash.slice(1), keys:[{id:17,name:'Fixture'}]
    }));`,
  )
  ;({ browser, script, css } = fixture)
})
after(async () => {
  await browser?.close()
})

const model = {
  model: 'demo-1',
  stream: true,
  tools: false,
  parallel: false,
  vision: false,
  reasoning: false,
}
const resource = {
  platform: 'kilo',
  product: 'pass',
  region: 'global',
  protocol: 'chat',
  enabled: true,
  billing_scope: 'personal/demo',
  entitlement_verified: true,
  account_id: 42,
  version: 5,
  models: [model],
  balance: null,
  success_rate: null,
  p95_ms: null,
}
const alias = 'provider/auto/demo'
const target = {
  account_id: 42,
  version: 5,
  product: 'pass',
  region: 'global',
  model: 'demo-1',
  paid_limit_minor: 0,
}
const route = { alias, mode: 'auto', version: 3, enabled: true, key_id: 17, targets: [target] }
const price = {
  platform: 'openai',
  product: 'api',
  unit: 'USD',
  scale: 1000,
  model: 'demo-1',
  version: 9,
  tiers: [
    { name: 'small', up_to_input: 0, input_per_million: 100, cached_per_million: 5, output_per_million: 125 },
  ],
  valid_from: '2027-01-01T00:00:00Z',
  valid_until: '2027-03-01T00:00:00Z',
  verified: true,
  source: 'test',
}
const button = (owner, name) => owner.getByRole('button', { name, exact: true })
async function choose(dialog, label, name) {
  await dialog.getByLabel(label, { exact: true }).click()
  await dialog.page().getByRole('option', { name, exact: true }).click()
}
async function visit(t, view, lang = 'en', width = 390, status = 200, sample) {
  const page = await browser.newPage({ viewport: { width, height: 860 } })
  if (sample) await page.clock.install()
  page.setDefaultTimeout(5000)
  const traffic = [],
    errors = []
  page.on('pageerror', (e) => errors.push(e.message))
  t.after(async () => {
    await page.close()
    assert.deepEqual(errors, [])
  })
  await page.route('**/*', (r) => {
    const u = new URL(r.request().url())
    if (u.origin !== 'http://dashboard.test') return r.abort()
    if (u.pathname === '/')
      return r.fulfill({
        contentType: 'text/html',
        body: '<!doctype html><html lang="' + lang + '"><body><div id="root"></div></body></html>',
      })
    const p = u.pathname.replace('/api/admin', '')
    const method = r.request().method()
    if (method !== 'GET') traffic.push({ p, method, data: r.request().postDataJSON() })
    if (method === 'PUT') return r.fulfill({ status: 409, json: { error: 'sensitive-fixture' } })
    if (status !== 200) return r.fulfill({ status, json: { error: 'sensitive-fixture' } })
    const responses = {
      '/provider-resources': { resources: [sample ?? resource], policy_version: 4, total: 1 },
      '/provider-resources/42': resource,
      '/provider-routes': { routes: [route] },
      '/provider-routes/preview': {
        preview_only: true,
        route_version: 3,
        policy_version: 4,
        decision: 'rejected',
        candidates: [
          {
            account_id: 42,
            action: 'excluded',
            reason: 'paid_fallback_disabled',
            source: 'provider',
            wait_ms: null,
          },
        ],
      },
      '/provider-models/diff': {
        changes: [{ model: 'demo-1', change: 'changed', aliases: [alias], price_versions: [9] }],
      },
      '/provider-models/approve': { provider: { ...resource, version: 6 } },
      '/provider-prices': { prices: [price], total: 1 },
      '/provider-prices/preview': {
        preview_only: true,
        tier: 'small',
        amount: 100,
        previous_amount: 95,
        delta: 5,
      },
      '/provider-audit': { events: [], total: 0 },
    }
    if (!(p in responses)) {
      errors.push(p)
      return r.abort()
    }
    return r.fulfill({ json: responses[p] })
  })
  await page.goto('http://dashboard.test/#' + view)
  await page.addStyleTag({ content: css })
  await page.addScriptTag({ content: script })
  await button(page, providerText(lang)(view)).click()
  const dialog = page.getByRole('dialog')
  await dialog.waitFor()
  return { page, dialog, traffic }
}
async function fits(dialog) {
  assert(
    await dialog.evaluate(
      (el) => el.scrollWidth <= el.clientWidth + 1 && el.clientWidth <= window.innerWidth,
    ),
  )
}
test('provider resource dialogs fit four languages at desktop and phone sizes', async (t) => {
  for (const lang of ['zh', 'zh-TW', 'en', 'ja'])
    for (const width of [375, 1440]) {
      const { page, dialog, traffic } = await visit(t, 'resources', lang, width)
      await dialog.getByText(/#42/).first().waitFor()
      await fits(dialog)
      assert.deepEqual(traffic, [])
      if (process.env.QUOTA_SCREENSHOTS)
        await page.screenshot({
          path: path.join(process.env.QUOTA_SCREENSHOTS, 'provider-' + lang + '-' + width + '.png'),
          animations: 'disabled',
        })
    }
})
test('rotation clears the secret on rejected save, invalidates verification and exposes no raw error', async (t) => {
  const { page, dialog, traffic } = await visit(t, 'resources')
  await button(dialog, 'Edit').click()
  await dialog.getByLabel('Rotate key').check()
  const input = dialog.locator('input[type="password"]')
  await input.fill('simulated-secret-value')
  assert(await button(dialog, 'Save').isDisabled())
  await dialog.getByLabel('I reviewed this change and its impact').check()
  await button(dialog, 'Save').click()
  await dialog.getByText(/Version conflict/).waitFor()
  assert.equal(await input.inputValue(), '')
  assert.equal(traffic.length, 1)
  assert.equal(traffic[0].data.provider.entitlement_verified, false)
  assert.equal(traffic[0].data.api_key, 'simulated-secret-value')
  assert.equal(traffic[0].data.confirmed, true)
  assert(!JSON.stringify(traffic[0].data.provider).includes('simulated-secret-value'))
  assert(!(await dialog.innerText()).includes('sensitive-fixture'))
  assert(
    !(await page.evaluate(() =>
      JSON.stringify([localStorage, sessionStorage]).includes('simulated-secret-value'),
    )),
  )
  await fits(dialog)
})
test('a confirmed balance expires during an open resource inspection', async (t) => {
  const { page, dialog } = await visit(t, 'resources', 'en', 390, 200, {
    ...resource,
    balance_age_s: 296,
    balance: 731,
    unit: 'credits',
    source: 'provider',
  })
  await dialog.getByText('731 credits').waitFor()
  await page.clock.fastForward(5500)
  await dialog.getByText('731 credits').waitFor({ state: 'hidden' })
})

test('model diff approval is explicit, scoped to one model and tied to the reviewed version', async (t) => {
  const { dialog, traffic } = await visit(t, 'resources')
  await button(dialog, 'Edit models').click()
  await dialog.getByLabel('Tools', { exact: true }).check()
  await button(dialog, 'Compare').click()
  await dialog.getByText(new RegExp(alias)).waitFor()
  assert.equal(traffic.length, 1)
  assert(await button(dialog, 'Approve change').isDisabled())
  await dialog.getByLabel('I reviewed this change and its impact').check()
  await button(dialog, 'Approve change').click()
  await dialog.getByText(/Approved/).waitFor()
  assert.deepEqual(traffic[1].data, {
    account_id: 42,
    expected_version: 5,
    models: [{ ...model, tools: true }],
    model: model.model,
    confirmed: true,
  })
})
test('client preview only posts feature flags, versions and size; changing inputs clears the result', async (t) => {
  const { dialog, traffic } = await visit(t, 'routes')
  await choose(dialog, 'Client key', '#17 · Fixture')
  await button(dialog, 'Read-only preview').click()
  await choose(dialog, 'Input size (KiB)', '64')
  await button(dialog, 'Read-only preview').click()
  await dialog.getByText(/Paid fallback disabled/).waitFor()
  assert.deepEqual(traffic, [
    {
      p: '/provider-routes/preview',
      method: 'POST',
      data: {
        key_id: 17,
        alias,
        policy_version: 4,
        expected_version: 3,
        input_bucket: 64,
        effort: '',
        capabilities: { stream: false, tools: false, parallel: false, reasoning: false, vision: false },
      },
    },
  ])
  await fits(dialog)
  await dialog.getByLabel('Vision').check()
  await dialog.getByText(/Paid fallback disabled/).waitFor({ state: 'hidden' })
})
test('route preview refuses responses containing targets outside the reviewed route', async (t) => {
  const { page, dialog } = await visit(t, 'routes')
  await choose(dialog, 'Client key', '#17 · Fixture')
  await button(dialog, 'Read-only preview').click()
  await page.route('**/api/admin/provider-routes/preview', (r) =>
    r.fulfill({
      json: {
        preview_only: true,
        route_version: 3,
        policy_version: 4,
        decision: 'selected',
        candidates: [
          {
            account_id: 999999,
            action: 'selected',
            reason: 'synthetic-private-reason',
            source: 'provider',
            wait_ms: 0,
          },
        ],
      },
    }),
  )
  await button(dialog, 'Read-only preview').click()
  await dialog.getByText(/Version conflict/).waitFor()
  assert.doesNotMatch(await dialog.innerText(), /999999|synthetic-private-reason/)
})

test('price simulation refuses mismatched delta and never enables confirmation', async (t) => {
  const { page, dialog } = await visit(t, 'prices')
  await button(dialog, 'Add · Version').click()
  await page.route('**/api/admin/provider-prices/preview', (r) =>
    r.fulfill({
      json: {
        preview_only: true,
        tier: 'small',
        amount: 100,
        previous_amount: 95,
        delta: -5,
      },
    }),
  )
  await button(dialog, 'Simulate bill').click()
  await dialog.getByRole('alert').waitFor()
  assert.equal(await button(dialog, 'Save').count(), 0)
})

test('price simulation pins reviewed bill and invalidates it when currency scale changes', async (t) => {
  const { dialog, traffic } = await visit(t, 'prices')
  await button(dialog, 'Add · Version').click()
  await button(dialog, 'Simulate bill').click()
  await dialog.getByText(/Difference · 5/).waitFor()
  assert.equal(traffic.length, 1)
  assert.equal(traffic[0].data.price.version, 9)
  assert.equal(traffic[0].data.price.verified, false)
  await fits(dialog)
  await dialog.getByLabel('Units per currency unit').fill('500')
  await button(dialog, 'Save').waitFor({ state: 'hidden' })
})
test('permission denied reveals no candidates or server text', async (t) => {
  const { dialog, traffic } = await visit(t, 'resources', 'en', 390, 403)
  await dialog.getByText('Access denied.').waitFor()
  assert(!(await dialog.innerText()).includes('sensitive-fixture'))
  assert(await button(dialog, 'Add').isDisabled())
  assert.deepEqual(traffic, [])
})
test('manual aliases lock region and product, automatic targets require explicit paid authorization', async (t) => {
  const { dialog, traffic } = await visit(t, 'routes')
  await choose(dialog, 'Client key', '#17 · Fixture')
  await button(dialog, 'Add').click()
  await choose(dialog, 'Authorized targets', '#42 · Kilo Pass · global · demo-1 · v5')
  assert.equal(await dialog.getByLabel('Route alias').inputValue(), 'provider/kilo/demo-1')
  assert(await dialog.getByLabel('Route alias').evaluate((el) => el.readOnly))
  await choose(dialog, 'Mode', 'Automatic')
  await dialog.getByLabel('Route alias').fill('provider/auto/new')
  await choose(dialog, 'Authorized targets', '#42 · Kilo Pass · global · demo-1 · v5')
  assert(await dialog.getByLabel('Allow paid fallback').isDisabled())
  await dialog.getByLabel('Paid limit · USD').fill('2000')
  await dialog.getByLabel('Daily limit · USD').fill('20')
  await dialog.getByLabel('Monthly limit · USD').fill('1000')
  await dialog.getByLabel('Allow paid fallback').check()
  await dialog.getByLabel('Allow cross-provider fallback').check()
  await fits(dialog)
  await dialog.getByLabel('I reviewed this change and its impact').check()
  await button(dialog, 'Save').click()
  await dialog.getByText(/Version conflict/).waitFor()
  assert.deepEqual(traffic, [
    {
      p: '/provider-routes',
      method: 'PUT',
      data: {
        key_id: 17,
        alias: 'provider/auto/new',
        mode: 'auto',
        version: 0,
        enabled: true,
        targets: [
          {
            ...target,
            paid_limit_minor: 2000,
            daily_limit_minor: 20,
            monthly_limit_minor: 1000,
            currency: 'USD',
            allow_paid_fallback: true,
            allow_cross_platform_fallback: true,
          },
        ],
      },
    },
  ])
})
