import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  ChartNoAxesCombined,
  ListFilter,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
} from 'lucide-react'
import { api } from '../api'
import type { QuotaForecastData, QuotaDecisions } from '../types'
import { quotaText } from '../locales/quotaPacing'
import { asNumber, ratio, localTime } from '../lib/quotaPacing'

function useWords() {
  const lang = useTranslation().i18n.language
  return {
    t: quotaText(lang),
    time: (value?: string | null) => localTime(value, lang),
  }
}
function Stats({ items }: { items: (string | number)[][] }) {
  return (
    <div className="grid grid-cols-2 gap-2 lg:grid-cols-4">
      {items.map(([name, val]) => (
        <div className="min-w-0 rounded-lg bg-muted/50 px-3 py-2" key={name}>
          <p className="text-xs text-muted-foreground">{name}</p>
          <strong className="text-base font-semibold tabular-nums">
            {val}
          </strong>
        </div>
      ))}
    </div>
  )
}
const table =
  'w-full text-left text-xs tabular-nums [&_td]:p-2 [&_th]:p-2 [&_tr]:border-b [&_th]:text-muted-foreground'
function Forecast({ data: f }: { data: QuotaForecastData }) {
  const { t, time } = useWords()
  const [focus, select] = useState(0)
  const deadline = Date.parse(f.expires_at ?? '')
  const [, tick] = useState(0)
  useEffect(() => {
    const remaining = deadline - Date.now()
    if (!(remaining > 0)) return
    const check = () => tick((n) => n + 1)
    const timer = window.setTimeout(check, remaining + 1)
    document.addEventListener('visibilitychange', check)
    return () => {
      window.clearTimeout(timer)
      document.removeEventListener('visibilitychange', check)
    }
  }, [deadline])
  if (!f.active || !f.hours?.length || !(deadline > Date.now()))
    return (
      <p className="rounded-lg bg-muted/40 p-4 text-sm">
        {t(f.active ? 'plan_fallback' : f.reason)} · {t(f.fallback)} · v
        {f.policy_version}
      </p>
    )
  const peak = Math.max(1, ...f.hours.map((v) => v.demand))
  const index = Math.min(focus, f.hours.length - 1)
  const current = f.hours[index]
  const resets = new Map<number, NonNullable<typeof f.resets>>()
  const hourOf = (at: string) =>
    Math.floor((Date.parse(at) - Date.parse(f.hours[0].at)) / 3600000)
  for (const r of f.resets ?? []) {
    const hour = hourOf(r.at)
    const bucket = resets.get(hour)
    if (bucket) bucket.push(r)
    else resets.set(hour, [r])
  }
  const findResets = (at: string) => resets.get(hourOf(at)) ?? []
  const sums = f.hours.reduce(
    (s, h) => [s[0] + h.demand, s[1] + h.sent, s[2] + h.gap],
    [0, 0, 0],
  )
  const delta = f.last_error
  return (
    <div className="grid min-w-0 gap-3">
      <p className="flex flex-wrap justify-between gap-1 text-xs text-muted-foreground">
        <span>
          {f.hours.length} h · v{f.version} · k = {f.k}/16 · {t('policy')} v
          {f.policy_version}
          {f.plan_policy_version != null &&
            f.plan_policy_version !== f.policy_version &&
            ' · ' + t('planPolicy') + ' v' + f.plan_policy_version}
        </span>
        <span>
          {t('valid')} {time(f.expires_at)} ·{' '}
          {Intl.DateTimeFormat().resolvedOptions().timeZone}
        </span>
      </p>
      <Stats
        items={[
          [t('demand'), sums[0]],
          [t('sent'), sums[1]],
          [t('gap'), sums[2]],
          [t('first'), ratio(f.early_ratio)],
        ]}
      />
      <div className="min-w-0 rounded-lg border p-3">
        <div className="mb-2 flex flex-wrap gap-3 text-xs">
          <span className="font-semibold">{time(current.at)}</span>
          <span>
            {t('demand')} {current.demand}
          </span>
          <span className="text-teal-700 dark:text-teal-400">
            ● {t('sent')} {current.sent}
          </span>
          <span className="text-orange-700 dark:text-orange-400">
            ● {t('gap')} {current.gap}
          </span>
        </div>
        <div
          className="relative flex h-32 min-w-0 items-end gap-0 sm:gap-px overflow-hidden bg-[linear-gradient(to_bottom,var(--border)_1px,transparent_1px)] bg-[size:100%_25%]"
          aria-hidden="true"
        >
          {f.hours.map((v, i) => (
            <div
              className={
                'relative flex h-full min-w-0 flex-1 flex-col justify-end ' +
                (i === index ? 'bg-primary/15' : '')
              }
              key={v.at}
              onMouseEnter={() => select(i)}
              onClick={() => select(i)}
            >
              {findResets(v.at).length > 0 && (
                <span className="absolute inset-y-0 border-l border-dashed border-violet-500/70" />
              )}
              <span
                className="bg-orange-500"
                style={{ height: (100 * v.gap) / peak + '%' }}
              />
              <span
                className="bg-teal-600"
                style={{ height: (100 * v.sent) / peak + '%' }}
              />
            </div>
          ))}
        </div>
        <input
          aria-label={t('time')}
          className="mt-1 block w-full accent-teal-600"
          type="range"
          min={0}
          max={f.hours.length - 1}
          value={index}
          onChange={(e) => select(Number(e.target.value))}
        />
        <div className="flex justify-between text-xs text-muted-foreground">
          <span>{time(f.hours[0].at)}</span>
          <span>{time(f.hours[f.hours.length - 1].at)}</span>
        </div>
        <div className="mt-2 text-xs text-violet-600 dark:text-violet-400">
          ┊ {t('reset')} ·{' '}
          {findResets(current.at)
            .map((r) => t(r.window) + ' ' + time(r.at))
            .join(' / ') || '—'}
        </div>
      </div>
      <div className="text-xs">
        {t('error')} ·{' '}
        {delta
          ? time(delta.Start) +
            ' → ' +
            time(delta.End) +
            ' · ' +
            delta.Actual +
            ' − ' +
            delta.Forecast +
            ' = ' +
            delta.Delta
          : '—'}
      </div>
      <details>
        <summary className="cursor-pointer text-sm font-medium">
          {t('compare')}
        </summary>
        <div className="overflow-x-auto">
          <table className={table}>
            <thead>
              <tr>
                <th>k</th>
                <th>{t('gap')}</th>
                {['traffic', 'cost', 'outage'].map((k) => (
                  <th key={k}>{t(k)}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {f.stress?.map((v) => (
                <tr
                  key={v.K}
                  className={v.K === f.k ? 'bg-teal-500/10 font-semibold' : ''}
                >
                  <td>{v.K}</td>
                  <td>{v.Nominal}</td>
                  {[v.Traffic, v.Cost, v.Outage].map((n, i) => (
                    <td key={i}>
                      {f.stress_enabled &&
                      !f.stress_enabled.includes(
                        ['traffic', 'cost', 'outage'][i],
                      )
                        ? '—'
                        : n}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </details>
      <details>
        <summary className="cursor-pointer text-sm font-medium">
          {t('details')}
        </summary>
        <div className="max-h-72 overflow-auto">
          <table className={table}>
            <thead>
              <tr>
                {['time', 'arrivals', 'demand', 'sent', 'gap', 'reset'].map(
                  (k) => (
                    <th key={k}>{t(k)}</th>
                  ),
                )}
              </tr>
            </thead>
            <tbody>
              {f.hours.map((h) => (
                <tr key={h.at}>
                  <td>{time(h.at)}</td>
                  <td>{h.arrivals}</td>
                  <td>{h.demand}</td>
                  <td>{h.sent}</td>
                  <td>{h.gap}</td>
                  <td>
                    {findResets(h.at)
                      .map((r) => t(r.window) + ' ' + time(r.at))
                      .join(' · ')}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </details>
    </div>
  )
}

function Decisions({
  data: d,
  offset,
  change,
}: {
  data: QuotaDecisions
  offset: number
  change: (v: number) => void
}) {
  const { t, time } = useWords(),
    m = d.metrics,
    a = m.activity
  return (
    <div className="grid min-w-0 gap-3">
      <Stats
        items={[
          [t('attempts'), a ? [a.sent, a.success, a.timeout].join(' / ') : '—'],
          [t('merge'), ratio(m.coalesced_ratio)],
          ['OAuth HTTP', m.oauth_calls],
          [t('queue') + ' (ms)', asNumber(m.queue_p95_upper_ms)],
        ]}
      />
      <p className="text-xs text-muted-foreground">
        {t('hour')} · {t('unknown')} {asNumber(a?.unknown)}
      </p>
      <div className="flex flex-wrap gap-2">
        {Object.entries(m.channels ?? {}).map(([k, x]) => (
          <span key={k} className="rounded bg-muted p-2 text-xs">
            {k} · {t('rate')} {ratio(x.success_ratio)} · P95 {x.p95_ms} ms · n=
            {x.samples}
          </span>
        ))}
      </div>
      <div className="flex items-center justify-between gap-2 text-xs">
        <span>
          {time(d.as_of)} · v{d.policy_version} · {d.total}
        </span>
        <div className="flex gap-1">
          <button
            type="button"
            aria-label="−25"
            disabled={!offset}
            className="rounded border p-1 disabled:opacity-40"
            onClick={() => change(Math.max(0, offset - 25))}
          >
            <ChevronLeft size={16} />
          </button>
          <button
            type="button"
            aria-label="+25"
            disabled={offset + 25 >= d.total}
            className="rounded border p-1 disabled:opacity-40"
            onClick={() => change(offset + 25)}
          >
            <ChevronRight size={16} />
          </button>
        </div>
      </div>
      <div className="max-h-96 overflow-auto">
        <table
          className={
            table + ' max-sm:block sm:min-w-[42rem] sm:[&_th]:whitespace-nowrap'
          }
        >
          <thead className="max-sm:sr-only">
            <tr>
              {['time', 'account', 'event', 'reason', 'version'].map((k) => (
                <th key={k}>{t(k)}</th>
              ))}
            </tr>
          </thead>
          <tbody className="max-sm:block">
            {d.decisions.map((e, i) => (
              <tr
                key={i}
                className="max-sm:grid max-sm:grid-cols-2 max-sm:[&>td:last-child]:col-span-2"
              >
                <td className="whitespace-nowrap">
                  {time(e.at)}
                  <br />
                  <code className="text-muted-foreground">{e.turn}</code>
                </td>
                <td>
                  {e.account_id ? '#' + e.account_id : '—'}
                  <br />
                  {t(e.source)}
                </td>
                <td>
                  {t(e.upstream ? 'upstream' : 'local')} ·{' '}
                  {t(e.stage === 'reserve' ? 'reserveStage' : e.stage)}
                  <br />
                  {t(e.action)}
                </td>
                <td>
                  <strong>{t(e.reason)}</strong>
                  {e.dimension &&
                    e.dimension !== 'unknown' &&
                    ' · ' + t(e.dimension)}
                  {e.secondary && ' · ' + t(e.secondary)}
                  <br />
                  {asNumber(e.wait_ms)} ms
                </td>
                <td>
                  <span className="sm:hidden">{t('version')} · </span>
                  {e.policy_version} / {e.route_version || '—'}
                  {e.subject_policy_version != null && (
                    <div>
                      {t('subjectVersion')} · {e.subject_policy_version || '—'}
                    </div>
                  )}
                  <br />
                  <code className="text-muted-foreground">{e.attempt}</code>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  )
}

export default function QuotaForecast({
  initial = 'forecast',
}: {
  initial?: 'forecast' | 'decisions'
}) {
  const { t } = useWords()
  const [tab, choose] = useState(initial),
    [open, expand] = useState(false),
    [offset, page] = useState(0)
  const [forecast, setForecast] = useState<QuotaForecastData>(),
    [decisions, setDecisions] = useState<QuotaDecisions>(),
    [failed, fail] = useState(false)
  const highWater = useRef({ policy: 0, plan: 0 })
  const lastDecisionPolicy = useRef(0)
  useEffect(() => {
    if (!open) return
    let stopped = false,
      task: AbortController | undefined,
      timer: number | undefined
    fail(false)
    setDecisions(undefined)
    setForecast(undefined)
    async function read() {
      if (!document.hidden) {
        const c = new AbortController()
        task = c
        const timeout = setTimeout(() => c.abort(), 8000)
        try {
          if (tab === 'forecast') {
            const f = await api.quotaForecast(c.signal)
            if (stopped || c.signal.aborted) throw new Error()
            const seen = highWater.current
            if (
              !Number.isSafeInteger(f.policy_version) ||
              f.policy_version < seen.policy ||
              (f.active &&
                (!Number.isSafeInteger(f.version) ||
                  !f.version ||
                  (f.policy_version === seen.policy && f.version < seen.plan)))
            )
              throw new Error()
            highWater.current = {
              policy: f.policy_version,
              plan: f.active
                ? f.version!
                : f.policy_version > seen.policy
                  ? 0
                  : seen.plan,
            }
            setForecast(f)
          } else {
            const d = await api.quotaDecisions(offset, c.signal)
            if (stopped || c.signal.aborted) throw new Error()
            if (
              !Number.isSafeInteger(d.policy_version) ||
              d.policy_version < lastDecisionPolicy.current
            )
              throw new Error()
            lastDecisionPolicy.current = d.policy_version
            setDecisions(d)
          }
          if (!stopped) fail(false)
        } catch {
          if (!stopped) {
            setForecast(undefined)
            setDecisions(undefined)
            fail(true)
          }
        } finally {
          clearTimeout(timeout)
        }
      }
      if (!stopped)
        timer = window.setTimeout(read, tab === 'forecast' ? 15000 : 5000)
    }
    void read()
    return () => {
      stopped = true
      task?.abort()
      clearTimeout(timer)
    }
  }, [tab, open, offset])
  return (
    <section className="mb-4 grid min-w-0 grid-cols-1 gap-3 rounded-xl border bg-card p-3 [overflow-wrap:anywhere]">
      <div className="flex flex-wrap items-center gap-2">
        {(['forecast', 'decisions'] as const).map((k) => (
          <button
            type="button"
            key={k}
            className={
              'inline-flex items-center gap-2 rounded-lg px-3 py-2 text-sm font-medium ' +
              (tab === k && open
                ? 'bg-primary text-primary-foreground'
                : 'hover:bg-muted')
            }
            onClick={() => {
              setForecast(undefined)
              setDecisions(undefined)
              expand(tab !== k || !open)
              choose(k)
              page(0)
            }}
            aria-expanded={tab === k && open}
          >
            {k === 'forecast' ? (
              <ChartNoAxesCombined size={16} />
            ) : (
              <ListFilter size={16} />
            )}
            {t(k)}
            <ChevronDown size={14} />
          </button>
        ))}
      </div>
      {open &&
        (failed ? (
          <p role="alert">{t('failed')}</p>
        ) : tab === 'forecast' && forecast ? (
          <Forecast data={forecast} />
        ) : tab === 'decisions' && decisions ? (
          <Decisions data={decisions} offset={offset} change={page} />
        ) : (
          <p role="status">{t('pending')}</p>
        ))}
    </section>
  )
}
