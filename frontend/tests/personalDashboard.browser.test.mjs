import test, { before, after } from 'node:test'
import assert from 'node:assert/strict'
import path from 'node:path'
import { readFileSync } from 'node:fs'
import { chromium } from 'playwright'

const host = 'urn:uuid:9163b9d2-c404-463d-8bcb-ca7cdac8838c'
const id = 'b781ac1d-1d3b-45df-96a5-d45bc33e3ca5'
const transfer = 'b657119a-3e26-4cf6-a491-c1ebece6d354'
const record = {
  Label: 'Test <img src=x>',
  ID: id,
  Version: 2,
  SelectionVersion: 0,
  State: 'active',
  Selected: false,
  Scopes: ['chatgpt.tokens.use.direct', 'resource.invoke', 'irrelevant.scope'],
  ExpiresAt: '2030-01-01T00:00:00Z',
}
const accounts = [
  { ...record, ID: '3747fff7-af5c-42fb-8038-14cdf23a35de', Selected: true, Label: 'Personal subscription' },
  record,
]
const html = readFileSync(new URL('../../cmd/personal_oauth/dashboard.html', import.meta.url), 'utf8')
const proof = 'fixture-proof'
const code = '06283179'
const origin = 'http://127.0.0.1:31399'
const nonce = 'ZXhhbXBsZQ=='
let browser
before(async () => {
  browser = await chromium.launch({ headless: true, executablePath: process.env.CHROMIUM_PATH || undefined })
})
after(async () => {
  await browser?.close()
})

const button = (el, name) => el.getByRole('button', { name, exact: true })
async function visit(
  ctx,
  { mock, locale = 'en', width = 375, clock = false, pair = false, confirm = true } = {},
) {
  const page = await browser.newPage({ locale, viewport: { width, height: 990 } })
  page.setDefaultTimeout(5000)
  const calls = [],
    errors = [],
    dialogs = []
  page.on('pageerror', (e) => errors.push(e.message))
  page.on('dialog', (d) => {
    dialogs.push(d.message())
    return confirm ? d.accept() : d.dismiss()
  })
  ctx.after(async () => {
    await page.close()
    assert.deepEqual(errors, [])
  })
  if (clock) await page.clock.install()
  await page.route('**/*', (route) => {
    const req = route.request(),
      url = req.url()
    if (url === origin + '/')
      return route.fulfill({
        contentType: 'text/html; charset=utf-8',
        headers: {
          'Content-Security-Policy':
            "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; connect-src 'self'; script-src 'nonce-" +
            nonce +
            "'; style-src 'nonce-" +
            nonce +
            "'",
          'Cache-Control': 'no-store',
          'Referrer-Policy': 'no-referrer',
        },
        body: html.replaceAll('__NONCE__', nonce).replace('__CODE__', code).replace('__SESSION__', proof),
      })
    if (url !== origin + '/manage' || req.method() !== 'POST') {
      errors.push(url)
      return route.abort()
    }
    const headers = req.headers(),
      body = req.postDataJSON()
    for (const [name, value] of Object.entries({
      'x-owner-session': proof,
      'content-type': 'application/json',
      origin,
    })) {
      if (headers[name] !== value) errors.push(name + '=' + headers[name])
    }
    if (headers.cookie || headers.referer) errors.push('unexpected browser credentials')
    calls.push({ step: +headers['x-owner-step'], body })
    if (mock) return mock(route, body, calls.length)
    return route.fulfill({ json: { host, accounts } })
  })
  await page.goto(origin + '/')
  if (!pair) await page.getByText(record.Label, { exact: true }).waitFor()
  return { page, calls, dialogs, card: page.locator('article').last() }
}

test('one-time pairing retries only list at the same step then clears the DOM by 15 minutes', async (ctx) => {
  const { page, calls } = await visit(ctx, {
    pair: true,
    clock: true,
    mock: (r, b, n) => (n === 1 ? r.fulfill({ status: 425 }) : r.fulfill({ json: { host, accounts } })),
  })
  await page.getByText(code).waitFor()
  assert.equal(await page.locator('input').count(), 0)
  assert.equal((await page.content()).includes(proof), false)
  await page.clock.fastForward(2000)
  await page.getByText(record.Label, { exact: true }).waitFor()
  assert.deepEqual(calls, [
    { step: 1, body: { action: 'list' } },
    { step: 1, body: { action: 'list' } },
  ])
  assert.equal((await page.content()).includes(code), false)
  await page.clock.fastForward(15 * 60 * 1000)
  await page.getByText(/Session expired/).waitFor()
  assert.equal(await page.locator('article,input,button').count(), 0)
  assert.equal((await page.content()).includes(host), false)
})

test('strict action fields, single-flight writes, stale version refresh and explicit confirmation', async (ctx) => {
  let release
  const responses = { login: 'committed', status: 'pending', signout: 'unconfirmed', reauth: 'unknown' }
  const { page, card, calls, dialogs } = await visit(ctx, {
    mock: async (r, b, n) => {
      if (n === 2) {
        await new Promise((resolve) => {
          release = resolve
        })
        return r.fulfill({ status: 409, body: 'sensitive-error' })
      }
      if (b.action === 'list')
        return r.fulfill({
          json: {
            host,
            accounts: accounts.map((a) => ({
              ...a,
              Version: n === 1 ? 2 : 3,
              SelectionVersion: n === 1 ? 0 : 4,
            })),
          },
        })
      return r.fulfill({ json: { host, transfer, status: responses[b.action] } })
    },
  })
  const change = button(card, 'Switch account')
  await change.click()
  await page.getByText(/Working/).waitFor()
  assert.ok(await change.isDisabled())
  assert.equal(calls.length, 2)
  release()
  await page.getByText(/Action failed/).waitFor()
  assert.equal((await page.content()).includes('sensitive-error'), false)
  await change.click()
  await page.getByText('Completed').waitFor()
  await button(card, 'Reauthorize').click()
  await page.getByText(/Unknown result/).waitFor()
  assert.ok(await button(card, 'Reauthorize').isDisabled())
  assert.ok(await button(page, 'Continue with ChatGPT').isDisabled())
  await button(page, 'Check transfer').click()
  await page.getByText('Transfer pending').waitFor()
  assert.ok(await button(card, 'Reauthorize').isDisabled())
  responses.status = 'committed'
  await button(page, 'Check transfer').click()
  await page.getByText('Transfer completed').waitFor()
  assert.ok(await button(card, 'Reauthorize').isEnabled())
  await button(card, 'Disable').click()
  await page.getByText('Completed').waitFor()
  await button(card, 'Sign out and request revocation').click()
  await page.getByText(/Remote revocation unconfirmed/).waitFor()
  const label = page.getByLabel('Non-sensitive account label')
  await label.fill('https://localhost/?code=demo')
  await button(page, 'Continue with ChatGPT').click()
  await page.getByText(/Use a short label/).waitFor()
  await label.fill('Work')
  await button(page, 'Continue with ChatGPT').click()
  await page.getByText('Transfer completed').waitFor()
  assert.equal(dialogs.length, 6)
  assert.ok(dialogs.every((v) => v.includes('ChatGPT subscription')))
  assert.deepEqual(
    calls.map((c) => c.step),
    Array.from({ length: 17 }, (_, i) => i + 1),
  )
  assert.ok(calls.every((v, i) => i % 2 || JSON.stringify(v.body) === '{"action":"list"}'))
  assert.deepEqual(
    calls.filter((_, i) => i % 2).map((v) => v.body),
    [
      { action: 'select', id, version: 2, selection: 0 },
      { action: 'select', id, version: 3, selection: 4 },
      { action: 'reauth', id, version: 3 },
      { action: 'status', transfer },
      { action: 'status', transfer },
      { action: 'disable', id, version: 3 },
      { action: 'signout', id, version: 3 },
      { action: 'login', label: 'Work' },
    ],
  )
})

test('cancel makes no write and an ambiguous network failure clears data without retry', async (ctx) => {
  const { page, card, calls } = await visit(ctx, {
    confirm: false,
    mock: (r, b, n) => (n === 1 ? r.fulfill({ json: { host, accounts } }) : r.abort()),
  })
  await button(card, 'Switch account').click()
  assert.equal(calls.length, 1)
  await button(page, 'Refresh list').click()
  await page.getByText(/Connection lost/).waitFor()
  assert.equal(await page.locator('article,input,button').count(), 0)
  assert.equal(calls.length, 2)
})

test('a forbidden response invalidates the paired window without a second request', async (ctx) => {
  const { page, calls } = await visit(ctx, {
    mock: (r, b, n) => (n === 1 ? r.fulfill({ json: { host, accounts } }) : r.fulfill({ status: 403 })),
  })
  await button(page, 'Refresh list').click()
  await page.getByText(/Connection lost/).waitFor()
  assert.equal(calls.length, 2)
  assert.equal((await page.content()).includes(host), false)
})

test('owner window supports four locales, no prefetch, no browser storage and safe text-only labels', async (ctx) => {
  assert.doesNotMatch(
    html,
    /innerHTML|localStorage|sessionStorage|document\.cookie|indexedDB|<link\b|<iframe\b|<form\b|<a\s/i,
  )
  assert.equal(html.match(/__NONCE__/g)?.length, 2)
  for (const locale of ['zh', 'zh-TW', 'ja', 'en'])
    for (const width of [375, 1440]) {
      const { page, calls } = await visit(ctx, { locale, width })
      await page
        .getByText(/Personal subscription/)
        .first()
        .waitFor()
      const stats = await page.evaluate(() => [
        document.documentElement.lang,
        document.documentElement.scrollWidth <= innerWidth,
        document.images.length,
        localStorage.length,
        sessionStorage.length,
        document.cookie,
      ])
      assert.deepEqual(stats, [locale, true, 0, 0, 0, ''])
      const dom = await page.content()
      assert.ok(dom.includes('resource.invoke') && !dom.includes('irrelevant.scope'))
      assert.equal(calls.length, 1)
      if (process.env.QUOTA_SCREENSHOTS)
        await page.screenshot({
          path: path.join(process.env.QUOTA_SCREENSHOTS, 'owner-' + locale + '-' + width + '.png'),
          fullPage: true,
        })
      await page.close()
    }
})
