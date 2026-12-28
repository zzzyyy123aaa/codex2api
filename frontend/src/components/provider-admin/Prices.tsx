import { Select } from '../ui/select'
import { useState } from 'react'
import { Calculator, Plus, RefreshCw, Trash2 } from 'lucide-react'
import { request } from '../../api'
import {
  channels,
  localDateValue,
  newTier,
  priceError,
  priceWrite,
  toISO,
  type Bill,
  type Platform,
  type Price,
  type Tier,
  type Usage,
} from '../../lib/providerAdmin'
import { Button } from '../ui/button'
import { Input } from '../ui/input'
import {
  Back,
  Check,
  Count,
  Field,
  PageBar,
  PlatformField,
  Save,
  Status,
  change,
  columns,
  hint,
  pageSize,
  panel,
  row,
  stack,
  useAction,
  usePage,
  useText,
  type Filter,
} from './Shared'

type Page = { prices: Price[] | null; total: number }
function blank(platform: Platform): Price {
  return {
    platform,
    product: channels[platform].product,
    unit: channels[platform].currency,
    model: '',
    source: '',
    version: 0,
    scale: 1_000_000,
    verified: false,
    valid_from: '',
    valid_until: '',
    tiers: [newTier(1)],
  }
}
async function quote(p: Price, sample: Usage) {
  const { platform, product, model, unit } = p
  const query = new URLSearchParams({ platform, product, model, unit, page_size: '1', page: '1' })
  const group = await request<Page>('/provider-prices?' + query, { timeoutMs: 15000, redirect: 'error' })
  const current = group.prices?.[0]
  if (
    current &&
    (!Number.isSafeInteger(current.version) ||
      current.version < 1 ||
      current.platform !== platform ||
      current.product !== product ||
      current.model !== model ||
      current.unit !== unit)
  ) {
    throw new Error('invalid price group')
  }
  const price = { ...priceWrite(p), version: current?.version ?? 0 }
  const bill = await change<Bill>('/provider-prices/preview', { price, ...sample })
  if (
    bill.preview_only !== true ||
    !Number.isSafeInteger(bill.amount) ||
    bill.amount < 0 ||
    (bill.previous_amount == null
      ? bill.delta !== null
      : bill.previous_amount < 0 || bill.amount - bill.previous_amount !== bill.delta) ||
    [bill.previous_amount, bill.delta].some((v) => v !== null && !Number.isSafeInteger(v))
  )
    throw new Error('invalid simulation')
  return { price, bill }
}
function PriceEditor({ initial, back, done }: { initial: Price; back: () => void; done: () => void }) {
  const t = useText()
  const [p, set] = useState({ ...initial, verified: false })
  const [from, start] = useState(localDateValue(initial.valid_from))
  const [until, end] = useState(localDateValue(initial.valid_until))
  const [usage, sample] = useState<Usage>({ input_tokens: 1000, cached_tokens: 200, output_tokens: 100 })
  const [snapshot, show] = useState<{ price: Price; bill: Bill }>()
  const action = useAction()
  function patch(v: Partial<Price>) {
    show(undefined)
    set({ ...p, ...v })
  }
  function tier(index: number, part: Partial<Tier>) {
    patch({ tiers: p.tiers.map((v, i) => (i === index ? { ...v, ...part } : v)) })
  }
  function simulate() {
    const card = { ...p, valid_from: toISO(from), valid_until: toISO(until) }
    const invalid = priceError(card, usage)
    if (invalid) return action.setError(invalid)
    show(undefined)
    void action.run(() => quote(card, usage), show)
  }
  function save() {
    if (!snapshot) return
    void action.run(() => change('/provider-prices', { price: snapshot.price, confirmed: true }, 'PUT'), done)
  }
  return (
    <fieldset className={stack} disabled={action.busy}>
      <Back back={back} title={t('prices') + ' · ' + t('add')} />
      <div className={stack} onChangeCapture={() => show(undefined)}>
        <section className={panel}>
          <div className={columns}>
            <Field title={t('platform')}>
              <PlatformField
                price
                value={p.platform}
                onSelect={(v) => {
                  if (v)
                    patch({
                      platform: v,
                      product: channels[v].product,
                      unit: channels[v].currency,
                      verified: false,
                    })
                }}
              />
            </Field>
            <Field title={t('model')}>
              <Input value={p.model} onChange={(e) => patch({ model: e.target.value })} />
            </Field>
            <Field title={t('source')}>
              <Input
                value={p.source}
                placeholder="internal-v1"
                onChange={(e) => patch({ source: e.target.value })}
              />
            </Field>
            <Field title={t('unit')}>
              <Select
                aria-label={t('unit')}
                value={p.unit}
                onValueChange={(unit) => patch({ unit })}
                options={[channels[p.platform].currency, ...(p.platform === 'kilo' ? ['credits'] : [])].map(
                  (unit) => ({ value: unit, label: unit }),
                )}
              />
            </Field>
            <Count title={t('scale')} min={1} value={p.scale} update={(scale) => patch({ scale })} />
            <Check title={t('verified')} checked={p.verified} change={(verified) => patch({ verified })} />
            <Field title={t('from')}>
              <Input type="datetime-local" step={1} value={from} onChange={(e) => start(e.target.value)} />
            </Field>
            <Field title={t('until')}>
              <Input type="datetime-local" step={1} value={until} onChange={(e) => end(e.target.value)} />
            </Field>
          </div>
          <p className={hint}>
            {t('pricingHint')} · {Intl.DateTimeFormat().resolvedOptions().timeZone}
          </p>
        </section>
        {p.tiers.map((v, i) => (
          <section className={panel} key={i}>
            <div className={columns}>
              <Field title={t('tier')}>
                <Input value={v.name} onChange={(e) => tier(i, { name: e.target.value })} />
              </Field>
              <Count
                title={t('ceiling')}
                value={v.up_to_input}
                disabled={i === p.tiers.length - 1}
                update={(up_to_input) => tier(i, { up_to_input })}
              />
              <Button
                size="sm"
                variant="ghost"
                disabled={p.tiers.length === 1}
                className="self-end"
                onClick={() => {
                  const next = p.tiers.filter((_, j) => j !== i)
                  next[next.length - 1] = { ...next[next.length - 1], up_to_input: 0 }
                  show(undefined)
                  patch({ tiers: next })
                }}
              >
                <Trash2 />
                {t('remove')}
              </Button>
              <Count
                title={t('input')}
                value={v.input_per_million}
                update={(input_per_million) => tier(i, { input_per_million })}
              />
              <Count
                title={t('cached')}
                value={v.cached_per_million}
                update={(cached_per_million) => tier(i, { cached_per_million })}
              />
              <Count
                title={t('output')}
                value={v.output_per_million}
                update={(output_per_million) => tier(i, { output_per_million })}
              />
            </div>
          </section>
        ))}
        <Button
          size="sm"
          variant="outline"
          disabled={p.tiers.length >= 32}
          onClick={() => {
            show(undefined)
            patch({ tiers: [...p.tiers, newTier(p.tiers.length + 1)] })
          }}
        >
          <Plus />
          {t('tier')}
        </Button>
        <section className={panel}>
          <strong>{t('simulate')} · Token</strong>
          <div className={columns}>
            <Count
              title={t('input')}
              value={usage.input_tokens}
              update={(v) => sample({ ...usage, input_tokens: v })}
            />
            <Count
              title={t('cached')}
              value={usage.cached_tokens}
              update={(v) => sample({ ...usage, cached_tokens: v })}
            />
            <Count
              title={t('output')}
              value={usage.output_tokens}
              update={(v) => sample({ ...usage, output_tokens: v })}
            />
          </div>
          <Button variant="secondary" onClick={simulate}>
            <Calculator />
            {t('simulate')}
          </Button>
        </section>
      </div>
      <Status {...action} reload={back} />
      {snapshot && (
        <section className={panel}>
          <strong>
            {snapshot.bill.tier} · {t('version')} {snapshot.price.version} → {snapshot.price.version + 1} ·{' '}
            {t(p.verified ? 'verified' : 'draft')}
          </strong>
          <p className={hint}>
            1 / {p.scale} {p.unit}
          </p>
          <div className={columns + ' tabular-nums'}>
            <span>
              {t('previousAmount')} · {snapshot.bill.previous_amount ?? t('unknown')}
            </span>
            <span>
              {t('amount')} · {snapshot.bill.amount}
            </span>
            <span>
              {t('delta')} · {snapshot.bill.delta ?? t('unknown')}
            </span>
          </div>
          <Save
            marker={JSON.stringify(snapshot.price)}
            onClick={save}
            disabled={action.error === 'conflict' || action.error === 'forbidden'}
          />
        </section>
      )}
    </fieldset>
  )
}

export function Prices() {
  const t = useText()
  const [filter, setFilter] = useState<Filter>('')
  const [page, select] = useState(1)
  const [draft, edit] = useState<Price>()
  const [saved, mark] = useState(false)
  const q = usePage<Page>('/provider-prices?page=' + page + '&page_size=' + pageSize + '&platform=' + filter)
  function back() {
    edit(undefined)
    mark(false)
    q.reload()
  }
  if (draft)
    return (
      <PriceEditor
        initial={draft}
        back={back}
        done={() => {
          back()
          mark(true)
          select(1)
        }}
      />
    )
  return (
    <div className={stack}>
      <div className={row}>
        <div className="min-w-0 flex-1">
          <PlatformField
            price
            all
            value={filter}
            onSelect={(v) => {
              setFilter(v)
              select(1)
              mark(false)
            }}
          />
        </div>
        <Button variant="outline" size="icon" aria-label={t('reload')} onClick={q.reload}>
          <RefreshCw />
        </Button>
        <Button disabled={!q.data} onClick={() => edit(blank(filter || 'openai'))}>
          <Plus />
          {t('add')}
        </Button>
      </div>
      <Status {...q} />
      {saved && <p role="status">{t('saved')}</p>}
      {q.data?.prices?.map((p) => (
        <article className={panel} key={JSON.stringify([p.platform, p.product, p.model, p.unit, p.version])}>
          <div className={row + ' justify-between'}>
            <strong>
              {t(p.platform)} · {p.model}
            </strong>
            <span className={hint}>
              {p.product} · v{p.version} · {t(p.verified ? 'verified' : 'draft')}
            </span>
          </div>
          <p className={hint}>
            {new Date(p.valid_from).toLocaleString()} – {new Date(p.valid_until).toLocaleString()} ·{' '}
            {p.source}
          </p>
          <div className={stack + ' rounded-md bg-muted/50 p-3'}>
            <p className={hint}>
              {[t('input'), t('cached'), t('output')].join(' / ')} · 1 / {p.scale} {p.unit} · 1M Token
            </p>
            {p.tiers.map((v) => (
              <span key={v.name} className="text-sm tabular-nums">
                {v.name} ≤ {v.up_to_input || '∞'} · {v.input_per_million} / {v.cached_per_million} /{' '}
                {v.output_per_million}
              </span>
            ))}
          </div>
          <Button variant="outline" size="sm" onClick={() => edit(p)}>
            <Plus />
            {t('add')} · {t('version')}
          </Button>
        </article>
      ))}
      <PageBar page={page} total={q.data?.total} select={select} />
    </div>
  )
}
