import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useAction } from '../../lib/actions'
import { api } from '../../lib/api'
import { dateTime } from '../../lib/fmt'
import { replace, useRoute, withParams } from '../../lib/router'
import { ssoMessage, startSSO, type SSOConfig } from '../../lib/sso'
import { Badge, Button, Card, Checkbox, Confirm, CopyText, Field, useToast } from '../../ui/kit'
import { tr, useT } from '../../i18n'
import { C } from '../../i18n/common'
import { S } from '../../i18n/settings'
import { SH } from '../../i18n/shell'

/** Optional sign-in through an OpenID Connect provider (settings → account). Nothing is offered until it is switched on. */
export function SSO() {
  const t = useT(S)
  const c = useT(C)
  const qc = useQueryClient()
  const toast = useToast()
  const { params } = useRoute()
  const q = useQuery({ queryKey: ['sso'], queryFn: () => api<SSOConfig>('/me/sso') })
  const [f, setF] = useState({ enabled: false, issuer: '', client_id: '', name: '' })
  const [secret, setSecret] = useState('')
  const [unlinking, setUnlinking] = useState(false)
  const d = q.data
  useEffect(() => { if (d) setF({ enabled: d.enabled, issuer: d.issuer, client_id: d.client_id, name: d.name }) }, [d])

  // back from the provider after linking
  const result = params.get('sso')
  useEffect(() => {
    if (!result) return
    toast(result === 'linked' ? 'good' : 'bad', result === 'linked' ? tr(S).ssoLinked : ssoMessage(tr(SH), result))
    replace('settings', withParams(params, { sso: undefined }))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [result])

  const save = useMutation({
    mutationFn: () => api<SSOConfig>('/me/sso', { method: 'PUT', body: secret ? { ...f, client_secret: secret } : f }),
    onSuccess: (r) => { toast('good', c.saved); setSecret(''); qc.setQueryData(['sso'], r) },
    onError: (e) => toast('bad', (e as Error).message),
  })
  const link = useMutation({ mutationFn: () => startSSO('/me/sso/link'), onError: (e) => toast('bad', (e as Error).message) })
  const unlink = useAction({ fn: () => api('/me/sso/link', { method: 'DELETE' }), success: t.ssoUnlinked, invalidate: [['sso']] })
  const set = (k: keyof typeof f) => (v: string) => setF((o) => ({ ...o, [k]: v }))
  const keepsSecret = !!d?.secret_set && f.issuer.trim() === d.issuer

  return (
    <Card title={t.ssoTitle} action={d?.enabled ? <Badge tone="good" dot>{t.badgeOn}</Badge> : <Badge>{t.badgeOff}</Badge>}>
      <div className="flex flex-col gap-3">
        <p className="text-[13px] text-subtle">{t.ssoHint}</p>
        <Checkbox isSelected={f.enabled} onChange={(v) => setF((o) => ({ ...o, enabled: v }))} isDisabled={!d}>{t.ssoEnable}</Checkbox>
        {(f.enabled || !!d?.issuer) && (
          <form className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
            {d && (
              <div className="flex flex-col gap-1">
                <span className="text-[13px] text-subtle">{t.ssoCallback}</span>
                <CopyText text={d.redirect_url} />
              </div>
            )}
            <Field label={t.ssoIssuer} value={f.issuer} onChange={set('issuer')} placeholder="https://id.example.com" autoComplete="off" mono />
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={t.ssoClientID} value={f.client_id} onChange={set('client_id')} autoComplete="off" mono />
              <Field label={t.ssoSecret} type="password" value={secret} onChange={setSecret} autoComplete="new-password" description={keepsSecret ? t.ssoSecretKept : t.ssoSecretHint} />
            </div>
            <Field label={t.ssoName} value={f.name} onChange={set('name')} description={t.ssoNameHint} autoComplete="off" />
          </form>
        )}
        <div><Button variant="primary" isPending={save.isPending} isDisabled={!d || (f.enabled && (!f.issuer.trim() || !f.client_id.trim()))} onPress={() => save.mutate()}>{c.save}</Button></div>
        {d?.enabled && (
          <div className="flex items-center gap-3 rounded-[10px] border px-3 py-2">
            <div className="min-w-0 flex-1">
              <div className="truncate text-sm font-medium">{d.identity ? d.identity.name : t.ssoNotLinked}</div>
              <div className="text-[12px] text-subtle">
                {d.identity ? `${t.ssoLinkedAt(dateTime(d.identity.created_at))} · ${d.identity.last_used_at ? t.pkLastUsed(dateTime(d.identity.last_used_at)) : t.pkNeverUsed}` : t.ssoLinkHint}
              </div>
            </div>
            {d.identity
              ? <Button variant="danger" onPress={() => setUnlinking(true)}>{t.ssoUnlink}</Button>
              : <Button isPending={link.isPending} onPress={() => link.mutate()}>{t.ssoLink}</Button>}
          </div>
        )}
      </div>
      <Confirm isOpen={unlinking} onOpenChange={setUnlinking} danger title={t.ssoUnlink} confirmLabel={t.ssoUnlink} onConfirm={() => unlink.mutate(undefined)} body={t.ssoUnlinkBody} />
    </Card>
  )
}
