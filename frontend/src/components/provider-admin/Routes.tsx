import { Select } from '../ui/select'
import { useState } from 'react'
import { Plus, ScanSearch, Trash2 } from 'lucide-react'
import { Button } from '../ui/button'
import { Input } from '../ui/input'
import {
  buckets,
  efforts,
  flags,
  manualAlias,
  routeError,
  routeProbe,
  routeWrite,
  targetOf,
  type ResourcePage,
  type Route,
  type RoutePreview,
  type Target,
  type Provider,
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

export type KeyOption = { id: number; name: string }

function Preview({ route, policy, back }: { route: Route; policy: number; back: () => void }) {
  const t = useText()
  const label = useLabel()
  const [features, set] = useState(flags())
  const [bucket, select] = useState(0)
  const [effort, setEffort] = useState('')
  const [result, show] = useState<RoutePreview>()
  const action = useAction()
  const payload = routeProbe(route, policy, features, bucket, effort)
  function run() {
    show(undefined)
    if (!payload) return action.setError('invalid')
    void action.run(
      () => change<RoutePreview>('/provider-routes/preview', payload),
      (data) => {
        if (
          data.preview_only !== true ||
          route.version !== data.route_version ||
          policy !== data.policy_version ||
          data.candidates?.some((c) => !route.targets.some((t) => t.account_id === c.account_id))
        ) {
          action.setError('conflict')
        } else show(data)
      },
    )
  }
  return (
    <fieldset disabled={action.busy} className={stack}>
      <Back back={back} title={route.alias} />
      <p className={hint}>
        Key #{route.key_id} · {t('route')} v{route.version} · {t('policy')} v{policy}
      </p>
      <div className={panel} onChangeCapture={() => show(undefined)}>
        <FeatureSet value={features} onChange={set} />
        <div className={columns}>
          <Field title={t('bucket')}>
            <Select
              aria-label={t('bucket')}
              value={String(bucket)}
              onValueChange={(v) => {
                select(Number(v))
                show(undefined)
              }}
              options={buckets.map((n) => ({
                value: String(n),
                label: n === 1025 ? '>1024' : n ? String(n) : t('unknown'),
              }))}
            />
          </Field>
          <Field title={t('effort')}>
            <Select
              aria-label={t('effort')}
              value={effort}
              onValueChange={(v) => {
                setEffort(v)
                show(undefined)
              }}
              options={efforts.map((level) => ({ value: level, label: level || '—' }))}
            />
          </Field>
          <Button className="self-end" onClick={run}>
            <ScanSearch />
            {t('preview')}
          </Button>
        </div>
      </div>
      <Status {...action} reload={back} />
      {result && (
        <section aria-live="polite" className={stack}>
          <strong>{label(result.decision)}</strong>
          {result.candidates?.map((c, i) => (
            <div key={i} className={panel}>
              <div className={row + ' justify-between'}>
                <strong>
                  #{c.account_id} · {label(c.action)}
                </strong>
                <span className={hint}>
                  {t('wait')} · {c.wait_ms == null ? t('unknown') : c.wait_ms + ' ms'}
                </span>
              </div>
              <p className={hint}>
                {label(c.source)} · {label(c.reason)}
              </p>
            </div>
          ))}
        </section>
      )}
    </fieldset>
  )
}

function Picker({ route, choose }: { route: Route; choose: (p: Provider, model: string) => void }) {
  const t = useText()
  const [page, select] = useState(1)
  const [filter, setFilter] = useState<Filter>('')
  const q = usePage<ResourcePage>(
    '/provider-resources?page=' + page + '&page_size=' + pageSize + '&platform=' + filter,
  )
  const options =
    q.data?.resources?.filter(
      (p) => p.enabled && !route.targets.some((v) => v.account_id === p.account_id),
    ) || []
  return (
    <div className={panel}>
      <PlatformField
        all
        value={filter}
        onSelect={(v) => {
          setFilter(v)
          select(1)
        }}
      />
      <Status {...q} />
      {q.data && (
        <Select
          value=""
          aria-label={t('targets')}
          placeholder={t('choose') + ' · ' + t('models')}
          onValueChange={(v) => {
            const [i, j] = v.split('/').map(Number)
            if (options[i]?.models[j]) choose(options[i], options[i].models[j].model)
          }}
          options={options.flatMap((p, i) =>
            p.models.flatMap((m, j) => {
              if (route.mode === 'manual' && route.alias && route.alias !== manualAlias(p.platform, m.model))
                return []
              return [
                {
                  value: i + '/' + j,
                  label:
                    '#' +
                    p.account_id +
                    ' · ' +
                    t(p.platform) +
                    ' · ' +
                    p.region +
                    ' · ' +
                    m.model +
                    ' · v' +
                    p.version,
                },
              ]
            }),
          )}
        />
      )}
      <PageBar page={page} total={q.data?.total} select={select} />
    </div>
  )
}

function Candidate({
  item,
  auto,
  update,
  remove,
}: {
  item: Target
  auto: boolean
  update: (v: Target) => void
  remove: () => void
}) {
  const t = useText()
  const q = usePage<Provider>('/provider-resources/' + item.account_id)
  const currency = item.region === 'global' ? 'USD' : 'CNY'
  const cap = item.paid_limit_minor
  return (
    <section className={panel}>
      <div className={row + ' justify-between'}>
        <strong>
          #{item.account_id} · {item.model} · v{item.version}
        </strong>
        <Button variant="ghost" size="sm" onClick={remove}>
          <Trash2 />
          {t('remove')}
        </Button>
      </div>
      <p className={hint}>
        {q.data ? t(q.data.platform) : item.product} · {item.region}
      </p>
      <Status {...q} />
      {q.data && (q.data.version !== item.version || !q.data.enabled) && (
        <p role="alert" className="text-destructive">
          {t('stale')}
        </p>
      )}
      {item.product !== 'subscription' && (
        <div className={columns}>
          <Count
            title={t('limit') + ' · ' + currency}
            value={cap}
            update={(v) =>
              update({
                ...item,
                paid_limit_minor: v,
                currency: v > 0 ? currency : '',
                allow_paid_fallback: v > 0 && item.allow_paid_fallback,
              })
            }
          />
          <Count
            title={t('daily') + ' · ' + currency}
            value={item.daily_limit_minor ?? 0}
            update={(v) => update({ ...item, daily_limit_minor: v })}
          />
          <Count
            title={t('monthly') + ' · ' + currency}
            value={item.monthly_limit_minor ?? 0}
            update={(v) => update({ ...item, monthly_limit_minor: v })}
          />
        </div>
      )}
      {auto && (
        <div className={row + ' gap-x-6'}>
          <Check
            title={t('cross')}
            checked={!!item.allow_cross_platform_fallback}
            change={(on) => update({ ...item, allow_cross_platform_fallback: on })}
          />
          {item.product !== 'subscription' && (
            <Check
              title={t('paid')}
              checked={!!item.allow_paid_fallback}
              disabled={!(cap > 0)}
              change={(on) => update({ ...item, allow_paid_fallback: on })}
            />
          )}
        </div>
      )}
    </section>
  )
}

function EditRoute({ initial, back, done }: { initial: Route; back: () => void; done: () => void }) {
  const t = useText()
  const [route, set] = useState({ ...initial, targets: initial.targets || [], enabled: true })
  const task = useAction()
  const auto = route.mode === 'auto'
  const targets = route.targets
  function submit() {
    const body = routeWrite(route)
    const error = routeError(body)
    if (error) return task.setError(error)
    void task.run(() => change<Route>('/provider-routes', body, 'PUT'), done)
  }
  function add(p: Provider, model: string) {
    set({
      ...route,
      alias: auto ? route.alias : manualAlias(p.platform, model),
      targets: [...targets, targetOf(p, model)],
    })
  }
  return (
    <fieldset disabled={task.busy} className={stack}>
      <Back
        back={back}
        title={'Key #' + route.key_id + ' · ' + (route.version ? 'v' + route.version : t('add'))}
      />
      <div className={columns}>
        <Field title={t('mode')}>
          <Select
            value={route.mode}
            disabled={!!route.version}
            aria-label={t('mode')}
            onValueChange={(v) => {
              const mode = v === 'auto' ? 'auto' : 'manual'
              if (mode !== route.mode)
                set({ ...route, mode, alias: mode === 'auto' ? 'provider/auto/' : '', targets: [] })
            }}
            options={[
              { value: 'manual', label: t('manual') },
              { value: 'auto', label: t('auto') },
            ]}
          />
        </Field>
        <div className="md:col-span-2">
          <Field title={t('alias')}>
            <Input
              value={route.alias}
              readOnly={!!route.version || !auto}
              placeholder={t('choose') + ' · ' + t('targets')}
              onChange={(e) => set({ ...route, alias: e.target.value })}
            />
          </Field>
        </div>
      </div>
      {auto && !route.version && <p className={hint}>{t('automaticName')}</p>}
      {initial.enabled && !!route.version && (
        <Check title={t('revoke')} checked={!route.enabled} change={(v) => set({ ...route, enabled: !v })} />
      )}
      {route.enabled && (
        <>
          <strong>
            {t('targets')} · {targets.length}
          </strong>
          <p className={hint}>{t('limitsHint')}</p>
          {targets.map((v, i) => (
            <Candidate
              key={v.account_id}
              item={v}
              auto={auto}
              update={(item) => set({ ...route, targets: targets.map((a, j) => (i === j ? item : a)) })}
              remove={() =>
                set({
                  ...route,
                  targets: targets.filter((a) => a.account_id !== v.account_id),
                  alias: targets.length === 1 && !auto && !route.version ? '' : route.alias,
                })
              }
            />
          ))}
          {targets.length < 32 && <Picker route={route} choose={add} />}
        </>
      )}
      <Status {...task} reload={back} />
      <Save
        disabled={task.error === 'conflict' || task.error === 'forbidden'}
        label={route.enabled ? 'save' : 'revoke'}
        marker={JSON.stringify(routeWrite(route))}
        onClick={submit}
      />
    </fieldset>
  )
}

export function Routes({ keys }: { keys: KeyOption[] }) {
  const t = useText()
  const [id, select] = useState(0)
  const [editing, setEditor] = useState<{ view: 'edit' | 'preview'; route: Route }>()
  const [saved, mark] = useState(false)
  const exists = keys.some((k) => k.id === id)
  const q = usePage<{ routes: Route[] | null }>(exists ? '/provider-routes?key_id=' + id : '')
  const meta = usePage<ResourcePage>('/provider-resources?page=1&page_size=1')
  function back() {
    setEditor(undefined)
    mark(false)
    q.reload()
    meta.reload()
  }
  if (exists && editing?.view === 'edit' && editing.route.key_id === id)
    return (
      <EditRoute
        initial={editing.route}
        back={back}
        done={() => {
          back()
          mark(true)
        }}
      />
    )
  if (exists && editing?.view === 'preview' && editing.route.key_id === id && meta.data)
    return <Preview route={editing.route} back={back} policy={meta.data.policy_version} />
  return (
    <div className={stack}>
      <div className={row}>
        <div className="min-w-0 flex-1">
          <Select
            value={exists ? String(id) : ''}
            aria-label={t('key')}
            placeholder={t('choose') + ' · ' + t('key')}
            onValueChange={(v) => {
              select(Number(v))
              mark(false)
              setEditor(undefined)
            }}
            options={keys.map((k) => ({ value: String(k.id), label: '#' + k.id + ' · ' + k.name }))}
          />
        </div>
        <Button
          disabled={!exists || !q.data || !meta.data}
          onClick={() =>
            setEditor({
              view: 'edit',
              route: { key_id: id, alias: '', version: 0, enabled: true, mode: 'manual', targets: [] },
            })
          }
        >
          <Plus />
          {t('add')}
        </Button>
      </div>
      <Status {...meta} />
      <Status {...q} />
      {saved && <span role="status">{t('saved')}</span>}
      {exists && q.data && !q.data.routes?.length && <p className={hint}>{t('empty')}</p>}
      {meta.data &&
        q.data?.routes
          ?.filter((r) => r.key_id === id)
          .map((r) => (
            <article className={panel} key={r.alias}>
              <div className={row + ' justify-between'}>
                <strong>{r.alias}</strong>
                <span className={hint}>
                  {t(r.mode)} · v{r.version} · {t(r.enabled ? 'enabled' : 'disabled')}
                </span>
              </div>
              {r.targets?.map((v) => (
                <p key={v.account_id} className={hint}>
                  #{v.account_id} · {v.region} · {v.model} · v{v.version}
                </p>
              ))}
              <div className={row}>
                <Button variant="outline" size="sm" onClick={() => setEditor({ view: 'edit', route: r })}>
                  {t('edit')}
                </Button>
                <Button
                  size="sm"
                  disabled={!r.enabled || !meta.data}
                  onClick={() => setEditor({ view: 'preview', route: r })}
                >
                  <ScanSearch />
                  {t('preview')}
                </Button>
              </div>
            </article>
          ))}
    </div>
  )
}
