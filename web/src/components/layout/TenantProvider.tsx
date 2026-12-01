import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react'
import { Navigate, useLocation, useNavigate } from 'react-router'
import { QueryClientProvider, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { api, onTenantGate } from '@/api/client'
import { keys, useSession } from '@/api/hooks'
import type { TenantVerify } from '@/api/types'
import { adoptCurrentTenantId, HOME_TENANT } from '@/lib/currentTenant'
import { mainClientOf, tenantClient } from '@/lib/tenantClient'
import { viewAsId } from '@/lib/viewAs'
import { t } from '@/i18n'
import { EmergencyBanner } from './EmergencyBanner'
import { VerifyDialog, VerifyGate } from './TenantVerify'

// The organisation the tab acts in, and the places the person may switch to (docs/api.md, "The current organisation").
// Under it every query reads through the QueryClient of the current organisation (lib/tenantClient), so what one
// organisation's page read is never on screen in another, and every request carries the organisation in its header
// (lib/currentTenant).

export interface Place {
  id: string
  // "" for the personal home.
  slug: string
  name: string
  home: boolean
  // What the organisation asks of this session before it is entered (a lock in the switcher); absent when nothing.
  verify?: TenantVerify
}

interface TenantState {
  // The emergency proof the session holds for the organization the tab is in: only its administration is open until
  // `until` (docs/api.md, "Emergency accounts"); null when the session holds none.
  emergency: { tenant: string; until: string } | null
  current: string
  // The personal home first, then the organisations the person is an active member of, by name.
  places: Place[]
  switching: boolean
  switchTo: (id: string) => void
}

const TenantContext = createContext<TenantState | null>(null)

// Where the person acts and where else they may. Without the provider (single-user mode, a view as a person, a test of
// one component) there is one place and nothing to switch.
export function useTenant(): TenantState {
  return (
    useContext(TenantContext) ?? {
      emergency: null,
      current: HOME_TENANT,
      places: [],
      switching: false,
      switchTo: () => undefined,
    }
  )
}

export function TenantProvider({ children }: { children: ReactNode }) {
  const session = useSession().data
  const user = session?.mode === 'accounts' ? session.user : null
  // No organisation in a view as a person: what the administrator sees is the person's, in the view's own terms.
  if (!user || viewAsId() !== null) {
    adoptCurrentTenantId(null)
    return children
  }
  return <Provider>{children}</Provider>
}

// Where an emergency proof reaches: the administration is the only place of the app that reads nothing it does not
// open, so every other address goes there.
function OnlyAdministration({ children }: { children: ReactNode }) {
  const { pathname } = useLocation()
  if (!pathname.startsWith('/admin')) return <Navigate to="/admin" replace />
  return children
}

function Provider({ children }: { children: ReactNode }) {
  const here = useQueryClient()
  const main = mainClientOf(here)
  const navigate = useNavigate()
  const user = useSession().data!.user!
  const [chosen, setChosen] = useState<string | null>(null)
  const [switching, setSwitching] = useState(false)

  const places = useMemo<Place[]>(() => {
    const orgs = (user.tenants ?? [])
      .filter((o) => o.state === 'active')
      .map((o): Place => ({
        id: o.id,
        slug: o.slug,
        name: o.name,
        home: false,
        ...(o.verify ? { verify: o.verify } : {}),
      }))
      .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id))
    return [{ id: HOME_TENANT, slug: '', name: t.tenantSwitcher.home, home: true }, ...orgs]
  }, [user.tenants])

  // The tab's own choice while it is still one of the person's places, else the one the server says (their last
  // choice, or the organisation they administer). Set before the children render: their requests carry it.
  const known = (id: string | null | undefined) => id != null && places.some((p) => p.id === id)
  const current = known(chosen) ? chosen! : known(user.current) ? user.current! : HOME_TENANT
  adoptCurrentTenantId(current)
  const client = useMemo(() => tenantClient(main, user.id, current), [main, user.id, current])

  // Entering a place: its cache, its header, and the server told for plain links.
  const enter = useCallback(
    (id: string) => {
      setSwitching(true)
      // What the old organisation was still reading is not wanted: it would carry the new header.
      void client.cancelQueries()
      adoptCurrentTenantId(id)
      setChosen(id)
      navigate('/')
      // The session says what the person holds where they now act; and the server remembers the choice for plain
      // links (a request without the header). A refusal means the person is no longer there: the session says so.
      void main.invalidateQueries({ queryKey: keys.session })
      api
        .setSessionTenant(id)
        .catch(() => toast.error(t.tenantSwitcher.failed))
        .finally(() => setSwitching(false))
    },
    [client, main, navigate],
  )

  // The organisation whose verification step is open as a dialog: the person chose it in the switcher, and it asks
  // more of the session than it has proved. Nothing of it is read until the step is taken.
  const [asking, setAsking] = useState<string | null>(null)
  const switchTo = useCallback(
    (id: string) => {
      const place = places.find((p) => p.id === id)
      if (id === current || switching || !place) return
      // An emergency proof is held already: the tab goes in, to the administration.
      if (place.verify && place.verify.code !== 'emergency_scope') setAsking(id)
      else enter(id)
    },
    [current, switching, places, enter],
  )

  // A request the organisation refused for want of its proof (it names itself in the answer): the session is read
  // again, and says which organisation asks what. The step is then shown, not an error.
  useEffect(() => onTenantGate(() => void main.invalidateQueries({ queryKey: keys.session })), [main])

  // A verification that came back failed says why (the server's redirect carries the code), once.
  const location = useLocation()
  useEffect(() => {
    const query = new URLSearchParams(location.search)
    const code = query.get('verify_error')
    if (code === null) return
    toast.error((t.tenantVerify.errors as Record<string, string | undefined>)[code] ?? t.tenantVerify.failed, {
      id: 'verify-error',
      duration: 10_000,
    })
    query.delete('verify_error')
    const rest = query.toString()
    navigate({ pathname: location.pathname, search: rest ? `?${rest}` : '' }, { replace: true })
  }, [location.pathname, location.search, navigate])

  // The security settings are the account's: they are opened from the personal home, which asks nothing.
  const toSecurity = useCallback(() => {
    setAsking(null)
    if (current !== HOME_TENANT) {
      void client.cancelQueries()
      adoptCurrentTenantId(HOME_TENANT)
      setChosen(HOME_TENANT)
      void main.invalidateQueries({ queryKey: keys.session })
      void api.setSessionTenant(HOME_TENANT).catch(() => undefined)
    }
    navigate('/settings/security')
  }, [current, client, main, navigate])

  const herePlace = places.find((p) => p.id === current)
  const asked = asking === null ? undefined : places.find((p) => p.id === asking)

  // The tab is in an organization it holds by its emergency proof: its administration, and the bar that says so.
  const holding = herePlace?.verify?.code === 'emergency_scope' ? herePlace.verify : null
  const emergency = useMemo(
    () => (herePlace && holding ? { tenant: herePlace.id, until: holding.until ?? '' } : null),
    [herePlace, holding],
  )
  const state = useMemo(
    () => ({ emergency, current, places, switching, switchTo }),
    [emergency, current, places, switching, switchTo],
  )
  return (
    <TenantContext.Provider value={state}>
      <QueryClientProvider client={client}>
        {herePlace && emergency && (
          <EmergencyBanner org={herePlace.name} until={emergency.until} onLeave={() => enter(HOME_TENANT)} />
        )}
        {herePlace?.verify && !emergency ? (
          // The organisation the tab is in asks: the step stands in place of its pages.
          <VerifyGate
            key={herePlace.id}
            place={herePlace}
            onVerified={() => main.invalidateQueries({ queryKey: keys.session })}
            onHome={() => enter(HOME_TENANT)}
            toSecurity={toSecurity}
          />
        ) : emergency ? (
          <OnlyAdministration>{children}</OnlyAdministration>
        ) : (
          children
        )}
        {asked?.verify && asked.id !== current && (
          <VerifyDialog
            key={asked.id}
            place={asked}
            onClose={() => setAsking(null)}
            onVerified={async () => {
              // The session says the organisation is open now; then it is entered.
              await main.invalidateQueries({ queryKey: keys.session })
              setAsking(null)
              enter(asked.id)
            }}
            toSecurity={toSecurity}
          />
        )}
      </QueryClientProvider>
    </TenantContext.Provider>
  )
}
