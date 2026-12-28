import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Activity, UserCheck } from 'lucide-react'
import { Button } from './ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from './ui/dialog'
import type { AccountRow } from '../types'
import { quotaText } from '../locales/quotaPacing'
import { asNumber, localTime } from '../lib/quotaPacing'

export function OwnerAccess() {
  const t = quotaText(useTranslation().i18n.language)
  return (
    <Dialog>
      <DialogTrigger asChild>
        <Button type="button" variant="outline" size="sm">
          <UserCheck />
          {t('personal')}
        </Button>
      </DialogTrigger>
      <DialogContent className="grid-cols-1 text-sm">
        <DialogHeader>
          <DialogTitle>{t('personal')} · Continue with ChatGPT</DialogTitle>
          <DialogDescription>{t('owner')}</DialogDescription>
        </DialogHeader>
        <code className="rounded-md bg-muted p-3 select-all">
          personal_oauth dashboard
        </code>
        <a
          href="https://chatgpt.com/#settings"
          target="_blank"
          rel="noreferrer"
          className="text-primary underline"
        >
          ChatGPT · {t('account')}
        </a>
      </DialogContent>
    </Dialog>
  )
}

export default function QuotaAccounts({
  rows,
  onOpenChange,
  status = 'ready',
}: {
  rows: AccountRow[]
  onOpenChange: (v: boolean) => void
  status?: 'loading' | 'ready' | 'error'
}) {
  const lang = useTranslation().i18n.language,
    t = quotaText(lang)
  const [open, show] = useState(false)
  // Expire the snapshot even if polling is suspended or never returns.
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    if (!open) return
    const tick = () => setNow(Date.now())
    tick()
    const id = window.setInterval(tick, 1000)
    document.addEventListener('visibilitychange', tick)
    return () => {
      window.clearInterval(id)
      document.removeEventListener('visibilitychange', tick)
    }
  }, [open])
  const fmt = (n?: number | null) => asNumber(n, 4)
  return (
    <Dialog
      open={open}
      onOpenChange={(v) => {
        show(v)
        onOpenChange(v)
      }}
    >
      <DialogTrigger asChild>
        <Button type="button" variant="outline" size="sm">
          <Activity />
          {t('live')}
        </Button>
      </DialogTrigger>
      {open && (
        <DialogContent className="grid-cols-1 text-sm sm:max-w-5xl [overflow-wrap:anywhere]">
          <DialogHeader className="pr-6">
            <DialogTitle>{t('live')}</DialogTitle>
            <DialogDescription>{t('liveHint')}</DialogDescription>
          </DialogHeader>
          <div className="grid min-w-0 gap-3">
            {status === 'error' && <p role="alert">{t('failed')}</p>}
            {status === 'loading' && <p role="status">{t('pending')}</p>}
            {status === 'ready' && !rows.length && <p>{t('unknown')}</p>}
            {status === 'ready' &&
              rows.map((a) => {
                const q = a.quota
                const old = q && !(Math.abs(now - Date.parse(q.as_of)) <= 15000)
                const stale = q?.windows.some(
                  (w) =>
                    w.stale ||
                    (w.valid_until != null &&
                      !(Date.parse(w.valid_until) > now)) ||
                    (w.reset != null && !(Date.parse(w.reset) > now)),
                )
                return (
                  <section
                    key={a.id}
                    className="grid min-w-0 gap-2 rounded-xl border p-3 tabular-nums"
                  >
                    <header className="flex flex-wrap items-center gap-2">
                      <strong>#{a.id}</strong>
                      {q ? (
                        <>
                          <span className="rounded bg-muted px-2 py-1 text-xs">
                            v{q.version} ·{' '}
                            {t(
                              old || (stale && q.reason === 'ready')
                                ? 'stale_sample'
                                : q.reason,
                            )}
                          </span>
                          {!old && q.bottleneck !== 'unknown' && (
                            <span>{t(q.bottleneck)}</span>
                          )}
                          <span className="text-xs text-muted-foreground">
                            {localTime(q.as_of, lang)}
                          </span>
                        </>
                      ) : (
                        t('pending')
                      )}
                    </header>
                    {q && !old && (
                      <>
                        {q.subject && (
                          <code className="select-all text-xs text-muted-foreground">
                            {q.subject}
                          </code>
                        )}
                        <div className="flex flex-wrap gap-x-5 gap-y-1 text-xs">
                          <span>
                            {t('weight')} {stale ? '—' : fmt(q.weight)}
                          </span>
                          <span>
                            {t('concurrency')}{' '}
                            {stale ? '—' : fmt(q.concurrency)}
                          </span>
                          <span>
                            {t('next')} {stale ? '—' : localTime(q.next, lang)}
                          </span>
                          <span>
                            {t('debt')} (s) {fmt(q.pending_age_sec)}
                          </span>
                        </div>
                        <div className="grid gap-2 md:grid-cols-2">
                          {q.windows.map((w) => {
                            const invalid =
                              w.stale ||
                              (w.valid_until != null &&
                                !(Date.parse(w.valid_until) > now)) ||
                              (w.reset != null && !(Date.parse(w.reset) > now))
                            return (
                              <div
                                key={w.dimension}
                                className="rounded-lg bg-muted/40 p-3 text-xs"
                              >
                                <div className="mb-2 flex flex-wrap justify-between gap-1 font-medium">
                                  <span>
                                    {t(w.dimension)} · {t(w.source)}
                                  </span>
                                  <span
                                    className={invalid ? 'text-amber-600' : ''}
                                  >
                                    {invalid
                                      ? t('stale_sample')
                                      : t(w.threshold_source)}
                                  </span>
                                </div>
                                {w.used != null && (
                                  <div className="my-2 h-1 overflow-hidden rounded bg-muted">
                                    <div
                                      className="h-full bg-teal-600"
                                      style={{
                                        width:
                                          Math.min(100, Math.max(0, w.used)) +
                                          '%',
                                      }}
                                    />
                                  </div>
                                )}
                                {[
                                  [
                                    t('used') + ' %',
                                    fmt(w.used) + ' / ' + fmt(w.target),
                                  ],
                                  [
                                    t('credit') + ' pp',
                                    [
                                      w.pending,
                                      invalid ? null : w.remaining,
                                      invalid ? null : w.credit,
                                    ]
                                      .map(fmt)
                                      .join(' / '),
                                  ],
                                  [
                                    t('pace') + ' pp/h',
                                    [w.fast, w.slow, invalid ? null : w.pace]
                                      .map(fmt)
                                      .join(' / '),
                                  ],
                                  [t('costUnit') + ' pp', fmt(w.cost)],
                                  [t('sample') + ' (s)', fmt(w.age_sec)],
                                  [
                                    t('hit'),
                                    invalid
                                      ? '—'
                                      : localTime(w.hit, lang) +
                                        (w.early_minutes != null
                                          ? ' (−' + w.early_minutes + ' min)'
                                          : ''),
                                  ],
                                  [t('reset'), localTime(w.reset, lang)],
                                  [
                                    t('residual') + ' pp',
                                    fmt(w.last_observed_residual),
                                  ],
                                ].map(([k, v]) => (
                                  <div
                                    key={k}
                                    className="flex flex-wrap justify-between gap-1 py-0.5"
                                  >
                                    <span className="text-muted-foreground">
                                      {k}
                                    </span>
                                    <span>{v}</span>
                                  </div>
                                ))}
                              </div>
                            )
                          })}
                        </div>
                      </>
                    )}
                  </section>
                )
              })}
          </div>
        </DialogContent>
      )}
    </Dialog>
  )
}
