import assert from 'node:assert/strict'
import test from 'node:test'
import {
  buckets,
  catalogWrite,
  priceWrite,
  routeWrite,
  channels,
  flags,
  localDateValue,
  manualAlias,
  modelError,
  newProvider,
  newTier,
  platforms,
  priceError,
  providerError,
  resourceWrite,
  routeError,
  routeProbe,
  targetOf,
  toISO,
} from './providerAdmin.ts'
import { messages, providerText } from '../locales/providerAdmin.ts'

const fake = 'test-only-generated'
function resource(platform) {
  const p = newProvider(platform)
  p.billing_scope = 'personal/project'
  p.models[0].model = 'model-1'
  if (platform === 'codex') p.account_id = 7
  return p
}
function saved(platform) {
  return { ...resource(platform), version: 3, enabled: true, account_id: 7 }
}
const route = {
  key_id: 9,
  alias: 'provider/auto/demo',
  mode: 'auto',
  version: 2,
  enabled: true,
  targets: [targetOf(saved('openai'), 'model-1')],
}
const card = {
  platform: 'bailian',
  product: 'payg',
  unit: 'CNY',
  model: 'm-1',
  version: 0,
  scale: 10000,
  valid_from: '2027-01-01T12:00:00.000Z',
  valid_until: '2027-02-01T12:00:00.000Z',
  tiers: [{ ...newTier(1), up_to_input: 100 }, newTier(2)],
  source: 'rate-v1',
  verified: false,
}
const usage = { input_tokens: 800, cached_tokens: 600, output_tokens: 20 }

test('provider editor matches the six server products, never grants paid fallback by default', () => {
  assert.equal(platforms.length, 6)
  for (const platform of platforms) {
    const p = resource(platform)
    assert.equal(providerError(p, platform === 'codex' ? '' : fake), undefined)
    assert.equal(p.enabled, false)
    assert.equal(p.entitlement_verified, false)
    assert.equal(p.region, channels[platform].region)
    const target = targetOf(saved(platform), 'model-1')
    assert.equal(target.paid_limit_minor, 0)
    assert(!target.allow_paid_fallback && !target.allow_cross_platform_fallback)
    assert.equal(
      manualAlias(platform, 'model-1'),
      'provider/' + platform + (['ark', 'bailian'].includes(platform) ? '/payg/' : '/') + 'model-1',
    )
  }
})
test('public projections do not carry credential fields and rotations invalidate Kilo entitlement', () => {
  const r = { ...saved('kilo'), api_key: fake, base_url: 'invalid', entitlement_verified: true }
  assert.equal(providerError({ ...r, billing_scope: 'personal/' + fake }, fake), 'credentialError')
  assert.equal(providerError(saved('codex'), fake), 'codexAccount')
  assert.equal(providerError({ ...r, billing_scope: 'unscoped' }, fake), 'scopeError')
  assert.equal(providerError(resource('openai'), ''), 'credentialError')
  assert(!JSON.stringify(resourceWrite(r, '')).includes(fake))
  assert(!('api_key' in resourceWrite(saved('codex'), fake)))
  const out = resourceWrite(r, fake)
  assert.equal(out.api_key, fake)
  assert.equal(out.provider.entitlement_verified, false)
  assert(!('base_url' in out.provider))
})
test('static models cannot imply unsupported capabilities', () => {
  const m = saved('kilo').models[0]
  assert.equal(modelError('kilo', [m, m]), 'modelCount')
  assert.equal(modelError('openai', [{ ...m, parallel: true, tools: false }]), 'invalidModel')
  assert.equal(modelError('kilo', [{ ...m, vision: true }]), 'invalidModel')
  assert.equal(modelError('kilo', [{ ...m, stream: false }]), 'invalidModel')
})
test('route target and native minor-unit limits reject unsafe edits', () => {
  const target = {
    ...route.targets[0],
    currency: 'USD',
    paid_limit_minor: 100,
    daily_limit_minor: 5,
    monthly_limit_minor: 80,
    allow_paid_fallback: true,
  }
  assert.equal(routeError({ ...route, targets: [target] }), undefined)
  for (const v of [
    { monthly_limit_minor: 101 },
    { daily_limit_minor: 95 },
    { daily_limit_minor: -1 },
    { paid_limit_minor: 0 },
    { paid_limit_minor: 1.5 },
    { paid_limit_minor: NaN },
    { paid_limit_minor: 2 ** 54 },
  ]) {
    assert.equal(routeError({ ...route, targets: [{ ...target, ...v }] }), 'limitError')
  }
  assert.equal(
    routeError({ ...route, mode: 'manual', alias: 'provider/openai/model-1', targets: [target] }),
    'limitError',
  )
  assert.equal(routeError({ ...route, targets: [target, target] }), 'targetError')
  assert.equal(routeError({ ...route, enabled: false, targets: [] }), undefined)
})
test('model, route, and price writes project only editable fields, including nested arrays', () => {
  const extra = { api_key: fake, headers: { authorization: fake }, url: fake }
  const inject = (v) => ({ ...v, ...extra })
  const models = saved('openai').models
  assert.deepEqual(catalogWrite(models.map(inject)), models)
  assert.deepEqual(
    JSON.parse(JSON.stringify(routeWrite({ ...inject(route), targets: route.targets.map(inject) }))),
    route,
  )
  assert.deepEqual(routeWrite({ ...route, enabled: false }).targets, [])
  assert.deepEqual(priceWrite({ ...inject(card), tiers: card.tiers.map(inject) }), card)
  assert.equal(routeProbe(route, 7, { ...flags(), parallel: true }, 0, ''), null)
})
test('preview strictly allowlists request metadata and rejects stale draft inputs', () => {
  const extra = { api_key: fake, headers: {}, url: 'invalid', input: 'ignored' }
  const copy = JSON.stringify(route)
  for (const size of buckets) {
    const req = routeProbe({ ...route, ...extra }, 7, { ...flags(), ...extra }, size, 'high')
    assert.deepEqual(req, {
      key_id: 9,
      alias: route.alias,
      expected_version: 2,
      policy_version: 7,
      capabilities: flags(),
      input_bucket: size,
      effort: 'high',
    })
  }
  assert.equal(routeProbe({ ...route, version: 0 }, 7, flags(), 1, 'high'), null)
  assert.equal(routeProbe(route, 7, flags(), 5, 'high'), null)
  assert.equal(routeProbe(route, 7, flags(), 4, 'bogus'), null)
  assert.equal(JSON.stringify(route), copy)
})
test('native price precision, terminal tiers, dates and cached counters', () => {
  assert.equal(priceError(card, usage), undefined)
  assert.equal(priceError({ ...card, platform: 'kilo', product: 'pass', unit: 'credits' }, usage), undefined)
  assert.equal(priceError({ ...card, unit: 'USD' }, usage), 'unitError')
  assert.equal(priceError({ ...card, scale: 0 }, usage), 'unitError')
  assert.equal(priceError({ ...card, valid_until: card.valid_from }, usage), 'dateError')
  assert.equal(priceError({ ...card, tiers: [newTier(1), newTier(2)] }, usage), 'tierError')
  assert.equal(
    priceError({ ...card, tiers: [{ ...newTier(1), input_per_million: 0.1 }] }, usage),
    'tierError',
  )
  assert.equal(priceError(card, { ...usage, cached_tokens: 801 }), 'usageError')
  assert.equal(priceError(card, { ...usage, output_tokens: 2 ** 40 + 1 }), 'usageError')
  assert.equal(priceError({ ...card, source: 'sk-synthetic' }, usage), 'sourceError')
  assert.equal(priceError({ ...card, valid_until: '2300-01-01T00:00:00Z' }, usage), 'dateError')
  assert.equal(
    priceError({ ...card, tiers: [{ ...newTier(1), up_to_input: 9e15 + 1 }, newTier(2)] }, usage),
    'tierError',
  )
  assert.equal(toISO(localDateValue(card.valid_from)), card.valid_from)
  assert.equal(toISO(''), '')
})
test('four locales provide all control labels', () => {
  for (const [term, values] of Object.entries(messages)) {
    assert.equal(values.length, 4)
    for (const [i, lang] of ['zh', 'zh-TW', 'en', 'ja'].entries()) {
      assert(providerText(lang)(term).trim())
      assert.equal(providerText(lang)(term), values[i])
    }
  }
})
