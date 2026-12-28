import { useState } from 'react'
import { Coins, History, Network, Server } from 'lucide-react'
import { Button } from './ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from './ui/dialog'
import { Resources } from './provider-admin/Resources'
import { Routes, type KeyOption } from './provider-admin/Routes'
import { Prices } from './provider-admin/Prices'
import {
  PageBar,
  Status,
  hint,
  pageSize,
  panel,
  row,
  stack,
  useLabel,
  usePage,
  useText,
} from './provider-admin/Shared'
import type { Audit } from '../lib/providerAdmin'

type Props = { view: 'resources' | 'prices' } | { view: 'routes'; keys: KeyOption[] }
function AuditLog() {
  const t = useText()
  const label = useLabel()
  const [page, select] = useState(1)
  const q = usePage<{ events: Audit[]; total: number }>(
    '/provider-audit?page=' + page + '&page_size=' + pageSize,
  )
  return (
    <div className={stack}>
      <Status {...q} />
      {q.data?.events?.map((e, i) => (
        <div className={panel} key={i}>
          <div className={row + ' justify-between'}>
            <strong>
              {label(e.action)} · v{e.version}
            </strong>
            <span className={hint}>{new Date(e.at).toLocaleString()}</span>
          </div>
          {e.account_id > 0 && (
            <p>
              {t('account')} · #{e.account_id}
            </p>
          )}
          {e.key_id > 0 && (
            <p>
              {t('key')} · #{e.key_id}
            </p>
          )}
        </div>
      ))}
      <PageBar page={page} total={q.data?.total} select={select} />
    </div>
  )
}

export default function ResourceDashboard(props: Props) {
  const t = useText()
  const [open, show] = useState(false)
  const [audit, toggle] = useState(false)
  const Icon = { resources: Server, routes: Network, prices: Coins }[props.view]
  return (
    <Dialog
      open={open}
      onOpenChange={(v) => {
        show(v)
        toggle(false)
      }}
    >
      <DialogTrigger asChild>
        <Button variant="outline" size="sm" type="button">
          <Icon />
          {t(props.view)}
        </Button>
      </DialogTrigger>
      {open && (
        <DialogContent className="grid-cols-1 text-sm [overflow-wrap:anywhere] sm:max-w-3xl">
          <DialogHeader className="pr-6">
            <div className={row + ' justify-between'}>
              <DialogTitle className={row}>
                <Icon className="size-5" />
                {t(props.view)}
              </DialogTitle>
              <Button
                variant={audit ? 'secondary' : 'ghost'}
                size="sm"
                aria-pressed={audit}
                onClick={() => toggle(!audit)}
              >
                <History />
                {audit ? t('back') : t('audit')}
              </Button>
            </div>
            <DialogDescription>
              {t(
                props.view === 'resources'
                  ? 'resourcesHint'
                  : props.view === 'routes'
                    ? 'routesHint'
                    : 'pricesHint',
              )}
            </DialogDescription>
          </DialogHeader>
          {audit ? (
            <AuditLog />
          ) : props.view === 'resources' ? (
            <Resources />
          ) : props.view === 'routes' ? (
            <Routes keys={props.keys} />
          ) : (
            <Prices />
          )}
        </DialogContent>
      )}
    </Dialog>
  )
}
