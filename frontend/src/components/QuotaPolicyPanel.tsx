import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { SlidersHorizontal, RefreshCw } from 'lucide-react'
import { Button } from './ui/button'
import { Select } from './ui/select'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from './ui/dialog'
import { api, AdminAPIError } from '../api'
import type { QuotaPolicy, QuotaSettings } from '../types'
import { quotaText } from '../locales/quotaPacing'
import { pct, fraction, validatePolicy, localTime } from '../lib/quotaPacing'

const fields = [
  'short_target',
  'long_target',
  'reserve',
  'burst',
  'sample_ttl_seconds',
  'queue_seconds',
  'horizon_hours',
  'recalc_minutes',
] as const
const input =
  'h-9 w-full min-w-0 rounded-md border bg-background px-2 tabular-nums'
const legacy = [
  'round_robin',
  'remaining_quota',
  'fill_first',
  'reset_5h_first',
]
function Editor({ onSaved }: { onSaved: (s: QuotaSettings) => void }) {
  const { t: base, i18n } = useTranslation()
  const t = quotaText(i18n.language)
  const [data, set] = useState<QuotaSettings>(),
    [message, notice] = useState(''),
    [pending, busy] = useState(false)
  const [subjects, text] = useState(''),
    [tick, reload] = useState(0)
  const [numbers, edit] = useState<Record<string, string>>({})
  const minimumVersion = useRef(0)
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    if (!data?.instances?.length) return
    const updateTime = () => setNow(Date.now())
    updateTime()
    const timer = window.setInterval(updateTime, 5000)
    document.addEventListener('visibilitychange', updateTime)
    return () => {
      window.clearInterval(timer)
      document.removeEventListener('visibilitychange', updateTime)
    }
  }, [data?.instances])
  function hydrate(d: QuotaSettings) {
    const p = d.quota_policy
    if (!Number.isSafeInteger(p.version) || p.version < minimumVersion.current)
      throw new Error('stale policy')
    minimumVersion.current = p.version
    set(d)
    text((p.subjects ?? []).join('\n'))
    edit(
      Object.fromEntries(
        fields.map((k, i) => [k, String(i < 3 ? pct(p[k]) : p[k])]),
      ),
    )
  }
  useEffect(() => {
    const c = new AbortController()
    const timeout = setTimeout(() => c.abort(), 10000)
    let active = true
    set(undefined)
    busy(true)
    api
      .quotaSettings(c.signal)
      .then((d) => {
        if (active && !c.signal.aborted) hydrate(d)
      })
      .catch(() => {
        if (active) notice(t('failed'))
      })
      .finally(() => {
        clearTimeout(timeout)
        if (active) busy(false)
      })
    return () => {
      active = false
      clearTimeout(timeout)
      c.abort()
    }
  }, [tick])
  const p = data?.quota_policy
  const update = (
    change: Partial<QuotaPolicy>,
    mode = data?.scheduler_mode,
  ) => {
    if (!data || !p || !mode) return
    set({ ...data, scheduler_mode: mode, quota_policy: { ...p, ...change } })
    notice('')
  }
  async function save() {
    if (!p || !data || pending) return
    const candidate = { ...p, subjects: subjects.split(/\s+/).filter(Boolean) }
    fields.forEach((k, i) => {
      const v = numbers[k]?.trim() ? Number(numbers[k]) : NaN
      candidate[k] = i < 3 ? fraction(v) : v
    })
    const error = validatePolicy(candidate, data.scheduler_mode)
    if (error) {
      notice(t('invalid') + ' · ' + t(error))
      return
    }
    if (
      !window.confirm(
        t('confirm') +
          ' v' +
          p.version +
          ' · ' +
          t(p.quota_mode) +
          ' · ' +
          data.scheduler_mode,
      )
    )
      return
    busy(true)
    try {
      const next = await api.saveQuotaSettings({
        quota_policy: candidate,
        scheduler_mode: data.scheduler_mode,
      })
      if (next.quota_policy.version !== p.version + 1) {
        set(undefined)
        notice(t('conflict'))
        reload((x) => x + 1)
        return
      }
      hydrate(next)
      onSaved(next)
      notice(t('saved'))
    } catch (e) {
      if (e instanceof AdminAPIError && e.status === 409) {
        set(undefined)
        notice(t('conflict'))
        reload((x) => x + 1)
      } else {
        if (e instanceof AdminAPIError && [401, 403].includes(e.status))
          set(undefined)
        const key =
          e instanceof AdminAPIError
            ? (e.details as { field?: string })?.field
            : undefined
        notice(
          typeof key === 'string' &&
            (Object.prototype.hasOwnProperty.call(candidate, key) ||
              key === 'scheduler_mode' ||
              key === 'instances')
            ? t('invalid') + ' · ' + t(key)
            : t('failed'),
        )
      }
    } finally {
      busy(false)
    }
  }
  return (
    <>
      {data && p && (
        <fieldset disabled={pending} className="grid min-w-0 gap-4">
          <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
            v{p.version} · {t('local')} v{data.applied_version} ·{' '}
            {t('instances')} ({data.instances?.length ?? 0})
          </div>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <label>
              {t('quota_mode')}
              <Select
                aria-label={t('quota_mode')}
                value={p.quota_mode}
                options={['off', 'observe', 'enforce'].map((value) => ({
                  value,
                  label: t(value),
                }))}
                onValueChange={(value) => {
                  const mode = value as QuotaPolicy['quota_mode']
                  update(
                    {
                      quota_mode: mode,
                      planner_enabled: mode !== 'off' && p.planner_enabled,
                    },
                    mode === 'enforce'
                      ? 'quota_paced'
                      : legacy.includes(data.scheduler_mode)
                        ? data.scheduler_mode
                        : 'round_robin',
                  )
                }}
              />
            </label>
            <label>
              {t('scheduler_mode')}
              <Select
                aria-label={t('scheduler_mode')}
                disabled={p.quota_mode === 'enforce'}
                value={data.scheduler_mode}
                onValueChange={(value) => update({}, value)}
                options={
                  p.quota_mode === 'enforce'
                    ? [{ value: 'quota_paced', label: 'quota_paced' }]
                    : legacy.map((value, i) => ({
                        value,
                        label: base(
                          'settings.schedulerMode' +
                            [
                              'RoundRobin',
                              'RemainingQuota',
                              'FillFirst',
                              'Reset5hFirst',
                            ][i],
                        ),
                      }))
                }
              />
            </label>
            <label>
              {t('fallback')}
              <Select
                aria-label={t('fallback')}
                value={p.fallback}
                onValueChange={(value) =>
                  update({ fallback: value as QuotaPolicy['fallback'] })
                }
                options={['early_reset', 'weighted'].map((value) => ({
                  value,
                  label: t(value),
                }))}
              />
            </label>
          </div>
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
            {fields.map((k, i) => (
              <label
                key={k}
                className="grid content-between gap-1 text-xs text-muted-foreground"
              >
                {t(k)}
                {i < 3 ? ' (%)' : ''}
                <input
                  className={input + ' text-sm text-foreground'}
                  type="number"
                  step={i < 3 ? 'any' : '1'}
                  value={numbers[k] ?? ''}
                  onChange={(e) => {
                    edit({ ...numbers, [k]: e.target.value })
                    notice('')
                  }}
                />
              </label>
            ))}
          </div>
          <div className="flex flex-wrap gap-3">
            {(
              [
                'refresh_preflight',
                'refresh_replay',
                'planner_enabled',
              ] as const
            ).map((k) => (
              <label className="flex items-center gap-2" key={k}>
                <input
                  type="checkbox"
                  disabled={k === 'planner_enabled' && p.quota_mode === 'off'}
                  checked={p[k]}
                  onChange={(e) => update({ [k]: e.target.checked })}
                />
                {t(k)}
              </label>
            ))}
          </div>
          <div className="flex flex-wrap gap-3 rounded-lg bg-muted/50 p-3">
            <strong>{t('stress_scenarios')}</strong>
            {['traffic', 'cost', 'outage'].map((k) => (
              <label key={k} className="flex items-center gap-2">
                <input
                  type="checkbox"
                  checked={p.stress_scenarios.includes(k)}
                  onChange={(e) =>
                    update({
                      stress_scenarios: e.target.checked
                        ? [...p.stress_scenarios, k]
                        : p.stress_scenarios.filter((v) => v !== k),
                    })
                  }
                />
                {t(k)}
              </label>
            ))}
          </div>
          <label className="grid gap-1">
            {t('subjects')}
            <textarea
              className={input + ' h-20 resize-y py-2 font-mono text-xs'}
              spellCheck={false}
              autoComplete="off"
              value={subjects}
              onChange={(e) => {
                text(e.target.value)
                notice('')
              }}
            />
          </label>
          <div className="grid gap-1 text-xs">
            {data.instances?.map((s) => {
              const fresh = Math.abs(now - Date.parse(s.last_seen)) < 45000
              return (
                <div
                  key={s.instance_id}
                  className="flex flex-wrap justify-between gap-2 rounded-md border px-3 py-2"
                >
                  <code>{s.instance_id}</code>
                  <span
                    className={
                      fresh && s.version === p.version && s.capability === 1
                        ? 'text-teal-600'
                        : 'text-amber-600'
                    }
                  >
                    v{s.version} · API {s.capability} ·{' '}
                    {localTime(s.last_seen, i18n.language)}
                    {!fresh && ' · ' + t('staleHeartbeat')}
                  </span>
                </div>
              )
            })}
          </div>
        </fieldset>
      )}
      <div className="flex flex-wrap items-center justify-end gap-2">
        <span role="status" className="mr-auto text-xs">
          {message}
        </span>
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={pending}
          onClick={() => {
            notice('')
            reload(tick + 1)
          }}
        >
          <RefreshCw className={pending ? 'animate-spin' : ''} />
          {t('reload')}
        </Button>
        <Button
          type="button"
          size="sm"
          disabled={pending || !data}
          onClick={() => void save()}
        >
          {t('apply')}
        </Button>
      </div>
    </>
  )
}
export default function QuotaPolicyPanel({
  onSaved,
}: {
  onSaved: (s: QuotaSettings) => void
}) {
  const [open, show] = useState(false)
  const t = quotaText(useTranslation().i18n.language)
  return (
    <Dialog open={open} onOpenChange={show}>
      <DialogTrigger asChild>
        <Button type="button" size="sm" variant="outline">
          <SlidersHorizontal />
          {t('policy')}
        </Button>
      </DialogTrigger>
      {open && (
        <DialogContent className="grid-cols-1 text-sm sm:max-w-3xl [overflow-wrap:anywhere]">
          <DialogHeader className="pr-6">
            <DialogTitle>{t('policy')}</DialogTitle>
            <DialogDescription>{t('scope')}</DialogDescription>
          </DialogHeader>
          <Editor onSaved={onSaved} />
        </DialogContent>
      )}
    </Dialog>
  )
}
