import { useEffect, useRef, useState } from 'react'
import { Plus, RefreshCw, Trash2 } from 'lucide-react'
import { Button } from '../ui/button'
import { Input } from '../ui/input'
import {
  capabilities,
  catalogWrite,
  modelError,
  newModel,
  newProvider,
  providerError,
  resourceWrite,
  type Model,
  type ModelDiff,
  type Platform,
  type Provider,
  type ResourcePage,
} from '../../lib/providerAdmin'
import {
  Back,
  Check,
  Count,
  FeatureSet,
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
  useLabel,
  usePage,
  useText,
  type Filter,
} from './Shared'

function ModelSummary({ models }: { models: Model[] }) {
  const t = useText()
  return (
    <div className={hint + ' space-y-1'}>
      {models.map((m) => (
        <p key={m.model}>
          <code className="text-foreground">{m.model}</code>{' '}
          {capabilities
            .filter((k) => m[k])
            .map((k) => t(k))
            .join(' · ')}
        </p>
      ))}
    </div>
  )
}
function Catalog({
  platform,
  value,
  update,
}: {
  platform: Platform
  value: Model[]
  update: (models: Model[]) => void
}) {
  const t = useText()
  return (
    <section className={stack}>
      <div className={row + ' justify-between'}>
        <strong>
          {t('models')} · {value.length}
        </strong>
        <Button
          variant="outline"
          size="sm"
          disabled={value.length >= 128}
          onClick={() => update([...value, newModel(platform)])}
        >
          <Plus />
          {t('added')}
        </Button>
      </div>
      {value.map((model, index) => {
        const patch = (part: Partial<Model>) =>
          update(value.map((m, i) => (i === index ? { ...m, ...part } : m)))
        return (
          <div key={index} className={panel}>
            <div className={row}>
              <Input
                className="flex-1"
                aria-label={t('model') + ' ' + (index + 1)}
                placeholder={t('model')}
                value={model.model}
                onChange={(e) => patch({ model: e.target.value })}
              />
              <Button
                variant="ghost"
                size="sm"
                disabled={value.length === 1}
                onClick={() => update(value.filter((_, i) => i !== index))}
              >
                <Trash2 />
                {t('remove')}
              </Button>
            </div>
            <FeatureSet chat={platform === 'kilo'} value={model} onChange={patch} />
          </div>
        )
      })}
    </section>
  )
}
function ModelHistory({ id, restore }: { id: number; restore: (next: Model[]) => void }) {
  const t = useText()
  const [page, select] = useState(1)
  const q = usePage<{ history: { version: number; models: Model[] }[]; total: number }>(
    '/provider-models/history?account_id=' + id + '&page=' + page + '&page_size=' + pageSize,
  )
  return (
    <div className={panel}>
      <Status {...q} />
      {q.data?.history?.map((r) => (
        <div key={r.version} className={row + ' justify-between border-b pb-2'}>
          <div>
            <strong>v{r.version}</strong>
            <ModelSummary models={r.models} />
          </div>
          <Button size="sm" variant="outline" onClick={() => restore(r.models)}>
            {t('compare')}
          </Button>
        </div>
      ))}
      <PageBar page={page} total={q.data?.total} select={select} />
    </div>
  )
}
function Models({ initial, back }: { initial: Provider; back: () => void }) {
  const t = useText()
  const [base, setBase] = useState(initial)
  const [models, setModels] = useState(initial.models)
  const [history, showHistory] = useState(false)
  const [diff, setDiff] = useState<ModelDiff[]>()
  const [approved, mark] = useState(false)
  const task = useAction()
  const payload = {
    account_id: base.account_id,
    expected_version: base.version,
    models: catalogWrite(models),
  }
  function compare(next: Model[]) {
    const error = modelError(base.platform, next)
    if (error) return task.setError(error)
    mark(false)
    setDiff(undefined)
    void task.run(
      () =>
        change<{ changes: ModelDiff[] }>('/provider-models/diff', { ...payload, models: catalogWrite(next) }),
      (data) => setDiff(data.changes || []),
    )
  }
  function approve(model: string) {
    void task.run(
      () =>
        change<{ provider: Provider }>('/provider-models/approve', { ...payload, model, confirmed: true }),
      (result) => {
        setBase(result.provider)
        setDiff(undefined)
        mark(true)
      },
    )
  }
  return (
    <fieldset className={stack} disabled={task.busy}>
      <Back back={back} title={'#' + base.account_id + ' · ' + t(base.platform) + ' · v' + base.version} />
      <p className={hint}>{t('impact')}</p>
      <Button variant="secondary" size="sm" aria-expanded={history} onClick={() => showHistory(!history)}>
        {t('history')}
      </Button>
      {history && (
        <ModelHistory
          key={base.version}
          id={base.account_id}
          restore={(next) => {
            setModels(next)
            showHistory(false)
            compare(next)
          }}
        />
      )}
      <Catalog
        platform={base.platform}
        value={models}
        update={(next) => {
          setModels(next)
          setDiff(undefined)
          mark(false)
        }}
      />
      <Button onClick={() => compare(models)}>{t('compare')}</Button>
      <Status {...task} reload={back} />
      {approved && <p role="status">{t('approved')}</p>}
      {diff?.length === 0 && <p role="status">{t('empty')}</p>}
      {diff?.map((item) => (
        <section key={item.model} className={panel}>
          <strong>
            {t(item.change)} · {item.model}
          </strong>
          {item.change !== 'added' && (
            <div>
              {t('before')}
              <ModelSummary models={base.models.filter((m) => m.model === item.model)} />
            </div>
          )}
          {item.change !== 'removed' && (
            <div>
              {t('after')}
              <ModelSummary models={models.filter((m) => m.model === item.model)} />
            </div>
          )}
          <p className={hint}>
            {t('alias')} · {item.aliases?.join(', ') || '—'}
          </p>
          <p className={hint}>
            {t('prices')} · {item.price_versions?.map((v) => 'v' + v).join(', ') || '—'}
          </p>
          <Save
            disabled={task.error === 'conflict' || task.error === 'forbidden'}
            label="approve"
            marker={item.model}
            onClick={() => approve(item.model)}
          />
        </section>
      ))}
    </fieldset>
  )
}

function EditResource({ initial, back, done }: { initial: Provider; back: () => void; done: () => void }) {
  const t = useText()
  const [p, update] = useState(initial)
  const task = useAction()
  const secret = useRef<HTMLInputElement>(null)
  const [inputRevision, changed] = useState(0)
  const [rotate, setRotate] = useState(false)
  const editing = p.version > 0
  const wantsKey = p.platform !== 'codex' && (!editing || rotate)
  const patch = (part: Partial<Provider>) => update({ ...p, ...part })
  function save() {
    const value = wantsKey ? secret.current?.value || '' : ''
    if (secret.current) secret.current.value = ''
    const error = providerError(p, value)
    if (error || (wantsKey && !value)) return task.setError(error ?? 'credentialError')
    void task.run(() => change('/provider-resources', resourceWrite(p, value), 'PUT'), done)
  }
  return (
    <fieldset className={stack} disabled={task.busy}>
      <Back back={back} title={editing ? '#' + p.account_id + ' · v' + p.version : t('add')} />
      <div className={panel}>
        <div className={columns}>
          <Field title={t('platform')}>
            {editing ? (
              t(p.platform)
            ) : (
              <PlatformField
                value={p.platform}
                onSelect={(v) => {
                  if (v) update(newProvider(v))
                }}
              />
            )}
          </Field>
          {p.platform === 'codex' && !editing && (
            <Count
              title={t('account')}
              min={1}
              value={p.account_id || NaN}
              update={(v) => patch({ account_id: v })}
            />
          )}
          <Field title={t('scope')}>
            <Input
              value={p.billing_scope}
              disabled={editing}
              placeholder={p.platform === 'kilo' ? 'personal/…' : ''}
              onChange={(e) => patch({ billing_scope: e.target.value })}
            />
          </Field>
        </div>
        <p className={hint}>
          {p.product} · {p.region} · {p.protocol}
        </p>
        {editing && p.platform !== 'codex' && (
          <Check
            title={t('rotate')}
            checked={rotate}
            change={(on) => {
              setRotate(on)
              if (on) patch({ entitlement_verified: false })
            }}
          />
        )}
        {wantsKey && (
          <Field title={t('secret')}>
            <Input
              key={p.platform}
              ref={secret}
              type="password"
              autoComplete="new-password"
              maxLength={8192}
              spellCheck={false}
              onChange={() => changed((n) => n + 1)}
            />
          </Field>
        )}
        <div className={row + ' gap-x-6'}>
          <Check title={t('enabled')} checked={p.enabled} change={(v) => patch({ enabled: v })} />
          {p.platform === 'kilo' && (
            <Check
              title={t('entitlement')}
              checked={p.entitlement_verified}
              disabled={rotate}
              change={(v) => patch({ entitlement_verified: v })}
            />
          )}
        </div>
        {editing && <p className={hint}>{t('rotateHint')}</p>}
      </div>
      {editing ? (
        <ModelSummary models={p.models} />
      ) : (
        <Catalog platform={p.platform} value={p.models} update={(models) => patch({ models })} />
      )}
      <Status {...task} reload={back} />
      <Save
        disabled={task.error === 'conflict' || task.error === 'forbidden'}
        marker={JSON.stringify([resourceWrite(p, ''), rotate, inputRevision])}
        onClick={save}
      />
    </fieldset>
  )
}

export function Resources() {
  const t = useText()
  const label = useLabel()
  const [platform, setPlatform] = useState<Filter>('')
  const [page, select] = useState(1)
  const [editor, setEditor] = useState<{ type: 'models' | 'edit'; p: Provider }>()
  const [saved, mark] = useState(false)
  const q = usePage<ResourcePage>(
    '/provider-resources?page=' + page + '&page_size=' + pageSize + '&platform=' + platform,
  )
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    if (!q.data || editor) return
    const tick = () => setNow(Date.now())
    tick()
    const timer = window.setInterval(tick, 1000)
    document.addEventListener('visibilitychange', tick)
    return () => {
      window.clearInterval(timer)
      document.removeEventListener('visibilitychange', tick)
    }
  }, [q.data, editor])
  function back() {
    setEditor(undefined)
    mark(false)
    q.reload()
  }
  if (editor?.type === 'models') return <Models initial={editor.p} back={back} />
  if (editor)
    return (
      <EditResource
        initial={editor.p}
        back={back}
        done={() => {
          back()
          mark(true)
        }}
      />
    )
  const unknown = t('unknown')
  return (
    <div className={stack}>
      <div className={row}>
        <div className="min-w-0 flex-1">
          <PlatformField
            all
            value={platform}
            onSelect={(v) => {
              select(1)
              setPlatform(v)
              mark(false)
            }}
          />
        </div>
        <Button variant="outline" size="icon" aria-label={t('reload')} onClick={q.reload}>
          <RefreshCw />
        </Button>
        <Button
          disabled={!q.data}
          onClick={() => setEditor({ type: 'edit', p: newProvider(platform || 'codex') })}
        >
          <Plus />
          {t('add')}
        </Button>
      </div>
      <Status {...q} />
      {saved && (
        <span role="status" className={hint}>
          {t('saved')}
        </span>
      )}
      {q.data?.resources?.map((p) => {
        const delta = Math.max(0, now - (q.requestedAt ?? now))
        const age = p.balance_age_s == null ? null : p.balance_age_s + Math.floor(delta / 1000)
        const expired = !!p.expires_at && !(Date.parse(p.expires_at) > now)
        const fresh = !expired && p.source === 'provider' && age != null && age >= 0 && age < 300
        return (
          <article key={p.account_id} className={panel}>
            <div className={row + ' justify-between'}>
              <strong>
                {t(p.platform)} · #{p.account_id}
              </strong>
              <span className={hint}>
                v{p.version} · {t(p.enabled ? 'enabled' : 'disabled')}
              </span>
            </div>
            <p className={hint}>
              {p.region} · {p.product} · {p.protocol} · {t('scope')} {p.billing_scope}
            </p>
            <div className="grid grid-cols-2 gap-3 rounded-lg bg-muted/50 p-3 md:grid-cols-3">
              {[
                [t('subject'), p.subject || unknown],
                [t('balance'), !fresh || p.balance == null ? unknown : p.balance + ' ' + (p.unit ?? '')],
                [
                  t('source'),
                  label(p.source) + ' · ' + t('age') + ' ' + (age == null ? unknown : age + ' s'),
                ],
                [t('expiry'), p.expires_at ? new Date(p.expires_at).toLocaleString() : unknown],
                [
                  t('success') + ' · ' + t('day'),
                  p.success_rate == null ? unknown : (p.success_rate * 100).toFixed(1) + '%',
                ],
                ['P95 · ' + t('day'), p.p95_ms == null ? unknown : p.p95_ms + ' ms'],
              ].map(([label, value]) => (
                <div key={label}>
                  <p className={hint}>{label}</p>
                  <span className="text-sm font-medium tabular-nums">{value}</span>
                </div>
              ))}
            </div>
            {p.platform === 'kilo' && (
              <p>{p.entitlement_verified && !expired ? t('entitlement') : 'Kilo Pass · ' + unknown}</p>
            )}
            <details>
              <summary className="cursor-pointer text-sm">
                {t('models')} · {p.models.length}
              </summary>
              <ModelSummary models={p.models} />
            </details>
            <div className={row}>
              <Button size="sm" variant="outline" onClick={() => setEditor({ type: 'edit', p })}>
                {t('edit')}
              </Button>
              <Button size="sm" variant="outline" onClick={() => setEditor({ type: 'models', p })}>
                {t('manageModels')}
              </Button>
            </div>
          </article>
        )
      })}
      <PageBar page={page} total={q.data?.total} select={select} />
    </div>
  )
}
