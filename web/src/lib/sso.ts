import type { SH } from '../i18n/shell'
import { api } from './api'

/** Single sign-on (OpenID Connect): /api/me/sso for the settings, /api/auth/sso for signing in. */
export type SSOConfig = {
  enabled: boolean; issuer: string; client_id: string; name: string; secret_set: boolean; redirect_url: string
  identity: { name: string; created_at: number; last_used_at: number } | null
}
export type SSOInfo = { enabled: boolean; name: string }

/** Leaves for the provider; it sends the browser back to the panel. */
export async function startSSO(path: '/auth/sso/begin' | '/me/sso/link') {
  location.assign((await api<{ url: string }>(path, { method: 'POST' })).url)
}

/** What went wrong, from the `sso` parameter the callback leaves in the address. */
export function ssoMessage(t: Pick<typeof SH.en, 'ssoErr' | 'ssoErrUnlinked' | 'ssoErrExpired' | 'ssoErrDenied' | 'ssoErrTaken' | 'ssoErrBlocked'>, code: string): string {
  return { unlinked: t.ssoErrUnlinked, expired: t.ssoErrExpired, denied: t.ssoErrDenied, taken: t.ssoErrTaken, blocked: t.ssoErrBlocked }[code] ?? t.ssoErr
}
