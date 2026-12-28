import { Select } from '../ui/select'
import { useEffect, useRef, useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { ArrowLeft, ChevronLeft, ChevronRight, LoaderCircle, RefreshCw } from 'lucide-react'
import { request, AdminAPIError } from '../../api'
import { capabilities, platforms, type Features, type Platform } from '../../lib/providerAdmin'
import { messages, providerText, type Term } from '../../locales/providerAdmin'
import { Button } from '../ui/button'
import { Input } from '../ui/input'

export function useText() {
  return providerText(useTranslation().i18n.language)
}
export function useLabel() {
  const t = useText()
  return (value?: string) => {
    if (!value) return t('unknown')
    if (value === 'unavailable') return t('offline')
    return Object.prototype.hasOwnProperty.call(messages, value) ? t(value as Term) : value
  }
}
function errorTerm(err: unknown): Term {
  if (err instanceof AdminAPIError) {
    if ([401, 403].includes(err.status)) return 'forbidden'
    if (err.status === 409) return 'conflict'
    if (err.status === 404) return 'unavailable'
    if (err.status === 400) return 'invalid'
  }
  return 'failed'
}
export function change<T>(path: string, payload: unknown, method: 'POST' | 'PUT' = 'POST') {
  return request<T>(path, { method, body: JSON.stringify(payload), redirect: 'error', timeoutMs: 15000 })
}
export function usePage<T>(url: string) {
  const [epoch, next] = useState(0)
  const [state, set] = useState<{
    url: string
    epoch: number
    value?: T
    error?: Term
    requestedAt?: number
  }>()
  useEffect(() => {
    if (!url) return
    let active = true
    const requestedAt = Date.now()
    const controller = new AbortController()
    const timer = window.setTimeout(() => controller.abort(), 15000)
    request<T>(url, { signal: controller.signal, redirect: 'error' })
      .then(
        (value) => {
          if (active) set({ url, epoch, value, requestedAt })
        },
        (err) => {
          if (active) set({ url, epoch, error: errorTerm(err) })
        },
      )
      .finally(() => window.clearTimeout(timer))
    return () => {
      active = false
      window.clearTimeout(timer)
      controller.abort()
    }
  }, [url, epoch])
  const current = state?.url === url && state.epoch === epoch ? state : null
  return {
    data: current?.value,
    requestedAt: current?.requestedAt,
    busy: !!url && !current,
    error: current?.error,
    reload: () => next((n) => n + 1),
  }
}
export function useAction() {
  const [error, setError] = useState<Term>()
  const [busy, setBusy] = useState(false)
  const lock = useRef(false)
  const active = useRef(true)
  useEffect(() => {
    active.current = true
    return () => {
      active.current = false
    }
  }, [])
  async function run<T>(task: () => Promise<T>, accept: (result: T) => void) {
    if (lock.current) return
    lock.current = true
    setBusy(true)
    setError(undefined)
    try {
      const data = await task()
      if (active.current) accept(data)
    } catch (e) {
      if (active.current) setError(errorTerm(e))
    } finally {
      lock.current = false
      if (active.current) setBusy(false)
    }
  }
  return { run, busy, error, setError }
}

export const stack = 'grid min-w-0 grid-cols-1 gap-3'
export const panel = stack + ' rounded-xl border bg-card p-3 sm:p-4'
export const row = 'flex min-w-0 flex-wrap items-center gap-2'
export const columns = 'grid min-w-0 gap-3 grid-cols-1 sm:grid-cols-2 md:grid-cols-3'
export const hint = 'text-xs leading-relaxed text-muted-foreground'
export type Filter = Platform | ''
export function PlatformField({
  value,
  onSelect,
  all,
  price,
}: {
  value: Filter
  onSelect: (v: Filter) => void
  all?: boolean
  price?: boolean
}) {
  const t = useText()
  return (
    <Select
      aria-label={t('platform')}
      value={value}
      onValueChange={(v) => onSelect(v as Filter)}
      options={[
        ...(all ? [{ value: '', label: t('all') }] : []),
        ...platforms.filter((p) => !(price && p === 'codex')).map((p) => ({ value: p, label: t(p) })),
      ]}
    />
  )
}
export function Field({ title, children }: { title: string; children: ReactNode }) {
  return (
    <label className="grid min-w-0 grid-cols-1 gap-1.5 text-xs font-medium">
      {title}
      {children}
    </label>
  )
}
export function Count({
  title,
  value,
  update,
  min = 0,
  disabled,
}: {
  title: string
  value: number
  update: (n: number) => void
  min?: number
  disabled?: boolean
}) {
  return (
    <Field title={title}>
      <Input
        type="number"
        required
        min={min}
        disabled={disabled}
        max={Number.MAX_SAFE_INTEGER}
        step={1}
        value={Number.isNaN(value) ? '' : value}
        onChange={(e) => update(e.target.valueAsNumber)}
      />
    </Field>
  )
}
export function Check({
  title,
  checked,
  change,
  disabled,
}: {
  title: string
  checked: boolean
  change: (on: boolean) => void
  disabled?: boolean
}) {
  return (
    <label className={row + ' text-sm has-disabled:opacity-60'}>
      <input
        className="size-4 accent-primary"
        type="checkbox"
        disabled={disabled}
        checked={checked}
        onChange={(e) => change(e.target.checked)}
      />
      {title}
    </label>
  )
}
export function FeatureSet({
  value,
  onChange,
  chat,
}: {
  value: Features
  onChange: (v: Features) => void
  chat?: boolean
}) {
  const t = useText()
  return (
    <div className={row + ' gap-x-4'}>
      {capabilities.map((k) => (
        <Check
          key={k}
          title={t(k)}
          checked={value[k]}
          disabled={(chat && k !== 'tools') || (k === 'parallel' && !value.tools)}
          change={(on) =>
            onChange({ ...value, [k]: on, ...(k === 'tools' && !on ? { parallel: false } : {}) })
          }
        />
      ))}
    </div>
  )
}
export function Status({ busy, error, reload }: { busy?: boolean; error?: Term; reload?: () => void }) {
  const t = useText()
  return error ? (
    <div role="alert" className={row + ' rounded-lg bg-destructive/10 px-3 py-2 text-sm text-destructive'}>
      {t(error)}
      {reload && (
        <Button variant="outline" type="button" size="sm" onClick={reload}>
          <RefreshCw />
          {t('reload')}
        </Button>
      )}
    </div>
  ) : busy ? (
    <div role="status" className={row + ' ' + hint}>
      <LoaderCircle className="size-4 animate-spin" />
      {t('loading')}
    </div>
  ) : null
}
export function Save({
  label = 'save',
  onClick,
  disabled = false,
  marker,
}: {
  label?: Term
  onClick: () => void
  disabled?: boolean
  marker: string
}) {
  const t = useText()
  // Key the confirmation to the exact non-secret proposal, including versions.
  const [confirmed, setConfirmed] = useState('')
  return (
    <div className={row + ' justify-between border-t pt-3'}>
      <Check
        title={t('confirm')}
        checked={marker === confirmed}
        change={(v) => setConfirmed(v ? marker : '')}
      />
      <Button
        type="button"
        variant={label === 'revoke' ? 'destructive' : 'default'}
        disabled={disabled || confirmed !== marker}
        onClick={() => {
          setConfirmed('')
          onClick()
        }}
      >
        {t(label)}
      </Button>
    </div>
  )
}
export function Back({ back, title }: { back: () => void; title: string }) {
  const t = useText()
  return (
    <div className={row}>
      <Button type="button" variant="ghost" size="sm" onClick={back}>
        <ArrowLeft />
        {t('back')}
      </Button>
      <strong>{title}</strong>
    </div>
  )
}
export const pageSize = 20
export function PageBar({
  page,
  total,
  select,
}: {
  page: number
  total?: number
  select: (v: number) => void
}) {
  const t = useText()
  if (total === undefined) return null
  if (total === 0 && page === 1) return <p className={hint}>{t('empty')}</p>
  if (page === 1 && total <= pageSize) return null
  return (
    <div className={row + ' justify-end text-sm'}>
      <Button size="sm" variant="outline" disabled={page === 1} onClick={() => select(page - 1)}>
        <ChevronLeft />
        {t('previous')}
      </Button>
      {page} / {Math.max(1, Math.ceil(total / pageSize))}
      <Button
        size="sm"
        variant="outline"
        disabled={page * pageSize >= total}
        onClick={() => select(page + 1)}
      >
        {t('next')}
        <ChevronRight />
      </Button>
    </div>
  )
}
