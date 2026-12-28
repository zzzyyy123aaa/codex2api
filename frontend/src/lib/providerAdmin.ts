// This is a closed mirror of auth/provider.go. No caller-selected origins.
export const channels = {
  codex: { product: 'subscription', region: 'global', protocol: 'codex', currency: '' },
  kilo: { product: 'pass', region: 'global', protocol: 'chat', currency: 'USD' },
  openai: { product: 'api', region: 'global', protocol: 'responses', currency: 'USD' },
  deepseek: { product: 'api', region: 'cn', protocol: 'responses', currency: 'CNY' },
  bailian: { product: 'payg', region: 'cn-beijing', protocol: 'responses', currency: 'CNY' },
  ark: { product: 'payg', region: 'cn-beijing', protocol: 'responses', currency: 'CNY' },
} as const
export type Platform = keyof typeof channels
export const platforms = Object.keys(channels) as Platform[]
export const capabilities = ['stream', 'tools', 'parallel', 'vision', 'reasoning'] as const
export type Features = Record<(typeof capabilities)[number], boolean>
export type Model = Features & { model: string }
export type Provider = {
  account_id: number
  version: number
  platform: Platform
  product: string
  region: string
  protocol: string
  enabled: boolean
  entitlement_verified: boolean
  billing_scope: string
  models: Model[]
}
export type Resource = Provider & {
  subject?: string
  source?: string
  balance_age_s?: number | null
  expires_at?: string | null
  balance?: number | null
  unit?: string
  success_rate?: number | null
  p95_ms?: number | null
}
export type ResourcePage = { resources: Resource[] | null; total: number; policy_version: number }
export type ModelDiff = {
  model: string
  change: 'added' | 'removed' | 'changed'
  aliases: string[] | null
  price_versions: number[] | null
}
export type Audit = { at: string; action: string; account_id: number; key_id: number; version: number }
export type Target = {
  account_id: number
  version: number
  model: string
  region: string
  product: string
  allow_paid_fallback?: boolean
  allow_cross_platform_fallback?: boolean
  paid_limit_minor: number
  currency?: string
  daily_limit_minor?: number
  monthly_limit_minor?: number
}
export type Route = {
  key_id: number
  alias: string
  mode: 'auto' | 'manual'
  enabled: boolean
  version: number
  targets: Target[]
}
export type RoutePreview = {
  preview_only: true
  route_version: number
  policy_version: number
  decision: string
  candidates:
    { account_id: number; action: string; reason: string; source: string; wait_ms: number | null }[] | null
}
export type Tier = {
  name: string
  up_to_input: number
  input_per_million: number
  cached_per_million: number
  output_per_million: number
}
export type Price = {
  platform: Platform
  product: string
  model: string
  unit: string
  scale: number
  version: number
  tiers: Tier[]
  valid_from: string
  valid_until: string
  source: string
  verified: boolean
}
export type Usage = { input_tokens: number; cached_tokens: number; output_tokens: number }
export type Bill = {
  preview_only: true
  amount: number
  previous_amount: number | null
  delta: number | null
  tier: string
}

const label = (s: string) =>
  /^[a-z0-9][a-z0-9._:+-]{0,95}(\/[a-z0-9][a-z0-9._:+-]{0,95}){0,3}$/i.test(s) && !/sk-|bearer/i.test(s)
const isCount = (v: number) => Number.isSafeInteger(v) && v >= 0
const isId = (v: number) => isCount(v) && v > 0
export const efforts = ['', 'low', 'medium', 'high', 'xhigh']
export const buckets = [0, 1, 4, 16, 64, 256, 1024, 1025]
export function flags(f: Partial<Features> = {}): Features {
  return {
    stream: !!f.stream,
    tools: !!f.tools,
    parallel: !!f.parallel,
    vision: !!f.vision,
    reasoning: !!f.reasoning,
  }
}
export function newModel(platform: Platform): Model {
  return { model: '', ...flags({ stream: channels[platform].protocol !== 'responses' }) }
}
export function newProvider(platform: Platform): Provider {
  const { product, region, protocol } = channels[platform]
  return {
    platform,
    product,
    region,
    protocol,
    account_id: 0,
    version: 0,
    billing_scope: '',
    enabled: false,
    entitlement_verified: false,
    models: [newModel(platform)],
  }
}
export function modelError(platform: Platform, models: Model[]) {
  if (models.length < 1 || models.length > 128 || new Set(models.map((m) => m.model)).size !== models.length)
    return 'modelCount'
  if (
    models.some(
      (m) =>
        !label(m.model) ||
        (m.parallel && !m.tools) ||
        (platform === 'kilo' && (!m.stream || m.vision || m.parallel || m.reasoning)),
    )
  )
    return 'invalidModel'
}
export function providerError(p: Provider, secret: string) {
  if (p.platform === 'codex' && (!isId(p.account_id) || secret)) return 'codexAccount'
  if (
    p.platform !== 'codex' &&
    ((p.version === 0 && !secret) || secret.length > 8192 || /\s|^enc:/.test(secret))
  )
    return 'credentialError'
  if (
    !label(p.billing_scope) ||
    (p.platform === 'kilo' && !/^(personal|organization)\//.test(p.billing_scope))
  )
    return 'scopeError'
  if (secret && [p.billing_scope, ...p.models.map((m) => m.model)].some((v) => v.includes(secret)))
    return 'credentialError'
  return modelError(p.platform, p.models)
}
// Strip read-only metrics and any future credential-like fields from server projections.
export const catalogWrite = (models: Model[]) => models.map((m) => ({ model: m.model, ...flags(m) }))

export function resourceWrite(p: Provider, secret: string) {
  const { platform, version, account_id, billing_scope, enabled } = p
  const provider: Provider = {
    ...newProvider(platform),
    version,
    account_id,
    billing_scope,
    enabled,
    entitlement_verified: platform === 'kilo' && !(secret && version > 0) && p.entitlement_verified,
    models: catalogWrite(p.models),
  }
  return { provider, confirmed: true, ...(secret && platform !== 'codex' ? { api_key: secret } : {}) }
}
export function manualAlias(platform: Platform, model: string) {
  return 'provider/' + platform + '/' + (channels[platform].product === 'payg' ? 'payg/' : '') + model
}
export function targetOf(p: Provider, model: string): Target {
  return {
    account_id: p.account_id,
    version: p.version,
    region: p.region,
    product: p.product,
    model,
    paid_limit_minor: 0,
  }
}
export function routeWrite(r: Route): Route {
  const { key_id, alias, mode, version, enabled } = r
  return {
    key_id,
    alias,
    mode,
    version,
    enabled,
    targets: enabled
      ? r.targets.map((t) => {
          const {
            account_id,
            version,
            model,
            region,
            product,
            paid_limit_minor,
            daily_limit_minor,
            monthly_limit_minor,
            currency,
            allow_paid_fallback,
            allow_cross_platform_fallback,
          } = t
          return {
            account_id,
            version,
            model,
            region,
            product,
            paid_limit_minor,
            daily_limit_minor,
            monthly_limit_minor,
            currency,
            allow_paid_fallback,
            allow_cross_platform_fallback,
          }
        })
      : [],
  }
}
export function priceWrite(p: Price): Price {
  const { platform, product, model, unit, version, scale, valid_from, valid_until, source, verified } = p
  return {
    platform,
    product,
    model,
    unit,
    version,
    scale,
    valid_from,
    valid_until,
    source,
    verified,
    tiers: p.tiers.map((t) => {
      const { name, up_to_input, input_per_million, cached_per_million, output_per_million } = t
      return { name, up_to_input, input_per_million, cached_per_million, output_per_million }
    }),
  }
}
export function routeError(r: Route) {
  if (
    !isId(r.key_id) ||
    !isCount(r.version) ||
    !r.alias.startsWith('provider/') ||
    !['manual', 'auto'].includes(r.mode) ||
    !label(r.alias.slice(9)) ||
    (r.mode === 'auto') !== r.alias.startsWith('provider/auto/')
  )
    return 'aliasError'
  if (!r.enabled) return r.version ? undefined : 'aliasError'
  if (
    r.targets.length < 1 ||
    r.targets.length > 32 ||
    new Set(r.targets.map((t) => t.account_id)).size !== r.targets.length
  )
    return 'targetError'
  for (const t of r.targets) {
    const { paid_limit_minor: cap, daily_limit_minor: day = 0, monthly_limit_minor: month = 0 } = t
    if (!isId(t.account_id) || !isId(t.version) || !label(t.model)) return 'targetError'
    if (
      ![day, month, cap].every(isCount) ||
      day > cap ||
      month > cap ||
      (month > 0 && day > month) ||
      (cap === 0
        ? !!t.currency || t.allow_paid_fallback
        : !['CNY', 'USD'].includes(t.currency || '') || t.product === 'subscription') ||
      (r.mode === 'manual' && (t.allow_cross_platform_fallback || t.allow_paid_fallback))
    )
      return 'limitError'
  }
}
export function routeProbe(r: Route, policy: number, features: Features, bucket: number, effort: string) {
  if (
    !r.enabled ||
    !isId(r.version) ||
    !isCount(policy) ||
    (features.parallel && !features.tools) ||
    !buckets.includes(bucket) ||
    !efforts.includes(effort) ||
    routeError(r)
  )
    return null
  return {
    key_id: r.key_id,
    alias: r.alias,
    expected_version: r.version,
    policy_version: policy,
    capabilities: flags(features),
    input_bucket: bucket,
    effort,
  }
}
export function newTier(n: number): Tier {
  return {
    name: 'tier-' + n,
    up_to_input: 0,
    input_per_million: 0,
    cached_per_million: 0,
    output_per_million: 0,
  }
}
export function priceError(p: Price, u: Usage) {
  if (!isCount(p.version)) return 'invalid'
  if (!label(p.model) || !label(p.source) || !/^[a-z0-9][a-z0-9._-]{0,63}$/i.test(p.source))
    return 'sourceError'
  if (
    !isId(p.scale) ||
    p.scale > 1e9 ||
    channels[p.platform].product !== p.product ||
    !((p.platform === 'kilo' && p.unit === 'credits') || (p.unit && p.unit === channels[p.platform].currency))
  )
    return 'unitError'
  const from = Date.parse(p.valid_from),
    until = Date.parse(p.valid_until)
  if (!(from > 0 && until > from && until <= 9223372036854)) return 'dateError'
  if (
    !p.tiers.length ||
    p.tiers.length > 32 ||
    new Set(p.tiers.map((t) => t.name)).size !== p.tiers.length ||
    p.tiers.some(
      (tier, i) =>
        !label(tier.name) ||
        tier.name.length > 96 ||
        !isCount(tier.up_to_input) ||
        tier.up_to_input > 9e15 ||
        (i === p.tiers.length - 1
          ? tier.up_to_input !== 0
          : tier.up_to_input <= (p.tiers[i - 1]?.up_to_input || 0)) ||
        [tier.input_per_million, tier.cached_per_million, tier.output_per_million].some(
          (v) => !isCount(v) || v > 9e15,
        ),
    )
  )
    return 'tierError'
  if (
    ![u.input_tokens, u.cached_tokens, u.output_tokens].every((v) => isCount(v) && v <= 2 ** 40) ||
    u.cached_tokens > u.input_tokens
  )
    return 'usageError'
}
export function localDateValue(iso: string) {
  const d = new Date(iso)
  return Number.isFinite(d.getTime())
    ? new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 19)
    : ''
}
export function toISO(local: string) {
  const d = new Date(local)
  return Number.isFinite(d.getTime()) &&
    localDateValue(d.toISOString()) === (local.length === 16 ? local + ':00' : local)
    ? d.toISOString()
    : ''
}
