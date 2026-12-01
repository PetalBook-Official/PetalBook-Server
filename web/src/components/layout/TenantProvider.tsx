import {
  createContext,
  Fragment,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import { Navigate, useLocation, useNavigate } from 'react-router'
import { QueryClientProvider, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { api, onTenantGate } from '@/api/client'
import { keys, useSession } from '@/api/hooks'
import type { TenantVerify } from '@/api/types'
import { adoptCurrentTenantId, HOME_TENANT } from '@/lib/currentTenant'
import { keepOnlyIn, setOfflineAllowed } from '@/lib/offline'
import { addressFor, addressSettled, addressSlug, parseAddress, settleAddress, writeAddressOrg } from '@/lib/orgAddress'
import { mainClientOf, tenantClient } from '@/lib/tenantClient'
import { viewAsId } from '@/lib/viewAs'
import { t } from '@/i18n'
import { ErrorState, PageFallback } from '@/components/common'
import { EmergencyBanner } from './EmergencyBanner'
import { VerifyDialog, VerifyGate } from './TenantVerify'
import { spaceOfPath, useOtherTenantOfSpace } from './useSpaceTenant'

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
  // The address names an organization that is not one of the person's: the app shows its ordinary not-found page, and
  // nothing that says whether such an organization exists.
  notFound: boolean
  // Moves the tab to an organization of the person's without a choice in the switcher (a link to a space of another
  // organization of theirs). Its verification step, if it asks one, is shown first, as for any entry.
  adopt: (id: string) => void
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
      notFound: false,
      adopt: () => undefined,
    }
  )
}

export function TenantProvider({ children }: { children: ReactNode }) {
  const session = useSession().data
  const user = session?.mode === 'accounts' ? session.user : null
  // No organisation in a view as a person: what the administrator sees is the person's, in the view's own terms.
  if (!user || viewAsId() !== null) {
    adoptCurrentTenantId(null)
    writeAddressOrg(null)
    setOfflineAllowed(undefined)
    return children
  }
  return <Provider>{children}</Provider>
}

// An address of an organization that the router was given whole (the sign-in page sends the person back to one): the
// organization is taken off it and the app goes on at the path inside, with the organization written back on.
export function StripOrgAddress() {
  const { pathname, search, hash } = useLocation()
  const navigate = useNavigate()
  useEffect(() => {
    const { slug, path } = parseAddress(pathname)
    writeAddressOrg(slug)
    navigate(slug === null ? '/' : { pathname: path, search, hash }, { replace: true })
  }, [pathname, search, hash, navigate])
  return null
}

// Where an emergency proof reaches: the administration is the only place of the app that reads nothing it does not
// open, so every other address goes there.
function OnlyAdministration({ children }: { children: ReactNode }) {
  const { pathname } = useLocation()
  if (!pathname.startsWith('/admin')) return <Navigate to="/admin" replace />
  return children
}

// The organization the address names is the tab's (`/o/{slug}/…`: lib/orgAddress); a space's own address leaves the
// tab where it is for the space to decide (SpaceGate); any other address is the personal home's, except the first one
// of the tab, which has no organization to say and takes the one the server remembers (a plain link, a bookmark).
function Provider({ children }: { children: ReactNode }) {
  const here = useQueryClient()
  const main = mainClientOf(here)
  const navigate = useNavigate()
  const location = useLocation()
  const user = useSession().data!.user!
  // The organization the tab was in, when the address does not say.
  const [kept, setKept] = useState<string | null>(null)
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

  const known = (id: string | null | undefined) => id != null && places.some((p) => p.id === id)
  // Where the tab was, while it is still one of the person's places, else the one the server says (their last choice,
  // or the organisation they administer).
  const fallback = known(kept) ? kept! : known(user.current) ? user.current! : HOME_TENANT
  const slug = addressSlug()
  const named = slug === null ? undefined : places.find((p) => !p.home && p.slug === slug)
  const notFound = slug !== null && !named
  const onSpace = location.pathname === '/s' || location.pathname.startsWith('/s/')
  const current = named ? named.id : slug !== null || onSpace || !addressSettled() ? fallback : HOME_TENANT
  // Set before the children render: their requests carry it, and their addresses.
  adoptCurrentTenantId(current)
  const herePlace = places.find((p) => p.id === current)
  const wanted = herePlace && !herePlace.home ? herePlace.slug : null
  writeAddressOrg(wanted)
  const client = useMemo(() => tenantClient(main, user.id, current), [main, user.id, current])

  // The organization asks for a verification, and the address is a space's: the space may be one of another
  // organization of the person's, and its pages (SpaceGate, which asks otherwise) are not shown until the step is
  // taken, so it is asked here, before the step is.
  // The same when the address names the organization: the space's place is entered instead, with its own address
  // (adopt, below).
  const lookup = useOtherTenantOfSpace(
    onSpace ? spaceOfPath(location.pathname) : '',
    herePlace?.verify !== undefined,
    current,
    places,
  )
  if (slug === null && lookup.tenant && kept !== lookup.tenant) setKept(lookup.tenant)

  // The tab's organization is kept for the addresses that do not say (a space's), and the session says what the person
  // holds where they now act: once for each change, whether it came from the switcher, a link or back and forward.
  if (kept !== current) setKept(current)
  const before = useRef<{ tenant: string; client: typeof client } | null>(null)
  // The tab has an address of its own from here on: one that names no organization is the personal home's.
  useEffect(() => {
    settleAddress(true)
    return () => settleAddress(false)
  }, [])
  useEffect(() => {
    const prev = before.current
    before.current = { tenant: current, client }
    if (prev && prev.tenant !== current) {
      // What the old organization was still reading is not wanted: it would carry the new header.
      void prev.client.cancelQueries()
      void main.invalidateQueries({ queryKey: keys.session })
    }
  }, [current, client, main])

  // The address shows the organization the tab is in: one that does not (a plain link, or a space's, opened in an
  // organization) is written again with it, in place, so that reload and back and forward keep it.
  // A space's address that names none is left to the space (SpaceGate writes it once it knows where the space is; for
  // an organization that asks for a verification it is known when the lookup above has ended).
  const spaceSettled = herePlace?.verify !== undefined && !lookup.pending && !lookup.tenant
  useEffect(() => {
    if (notFound || slug === wanted || (slug === null && onSpace && !spaceSettled)) return
    navigate({ pathname: location.pathname, search: location.search, hash: location.hash }, { replace: true })
  }, [notFound, slug, wanted, onSpace, spaceSettled, navigate, location.pathname, location.search, location.hash])

  // The copies on this device are kept per organization: of the personal home and those that ask nothing more of
  // this session. The others go (an organization left, one that asks for a verification, a closed one); a session for
  // one organization only keeps none.
  const scoped = Boolean(user.scoped)
  const allowedTenants = useMemo(
    () => (scoped ? new Set<string>() : new Set(places.filter((p) => !p.verify).map((p) => p.id))),
    [places, scoped],
  )
  setOfflineAllowed(allowedTenants)
  useEffect(() => {
    if (!scoped) void keepOnlyIn(user.id, allowedTenants).catch(() => undefined)
  }, [user.id, scoped, allowedTenants])

  // Entering a place: the address of its own, and the server told for plain links.
  const enter = useCallback(
    (id: string) => {
      const place = places.find((p) => p.id === id)
      if (!place) return
      setSwitching(true)
      adoptCurrentTenantId(id)
      writeAddressOrg(place.home ? null : place.slug)
      setKept(id)
      navigate('/')
      // The server remembers the choice for plain links (a request without the header). A refusal means the person is
      // no longer there: the session says so.
      api
        .setSessionTenant(id)
        .catch(() => toast.error(t.tenantSwitcher.failed))
        .finally(() => setSwitching(false))
    },
    [places, navigate],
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
      adoptCurrentTenantId(HOME_TENANT)
      writeAddressOrg(null)
      setKept(HOME_TENANT)
      void api.setSessionTenant(HOME_TENANT).catch(() => undefined)
    }
    navigate('/settings/security')
  }, [current, navigate])

  const asked = asking === null ? undefined : places.find((p) => p.id === asking)

  // The tab is in an organization it holds by its emergency proof: its administration, and the bar that says so.
  const holding = herePlace?.verify?.code === 'emergency_scope' ? herePlace.verify : null
  const emergency = useMemo(
    () => (herePlace && holding ? { tenant: herePlace.id, until: holding.until ?? '' } : null),
    [herePlace, holding],
  )
  // A link that leads to a place of the person's (a space of it): the tab goes there, as for a choice made in the
  // switcher but for the address, which is the link's own. When that address names another organization (a link kept
  // from before the space moved, or one to a space of the personal home under `/o/{slug}/`), the organization it names
  // would put the tab straight back: the address is written again, in place, for the place the space is in (the plain
  // path for the home). The path inside is the same, so the router's location does not change: only the address does,
  // before anything renders again, with no entry added to the history.
  const adopt = useCallback(
    (id: string) => {
      const place = places.find((p) => p.id === id)
      if (id === current || !place) return
      if (addressSlug() !== null) {
        const to = place.home ? null : place.slug
        writeAddressOrg(to)
        const { path } = parseAddress(window.location.pathname)
        window.history.replaceState(
          window.history.state,
          '',
          addressFor(to, path) + window.location.search + window.location.hash,
        )
      }
      adoptCurrentTenantId(id)
      setKept(id)
    },
    [current, places],
  )
  // The address is the browser's, written outside React (adopt writes it, then moves the tab): an effect's work.
  useEffect(() => {
    // eslint-disable-next-line react-hooks/set-state-in-effect
    if (slug !== null && lookup.tenant) adopt(lookup.tenant)
  }, [slug, lookup.tenant, adopt])
  const state = useMemo(
    () => ({ emergency, current, places, switching, switchTo, notFound, adopt }),
    [emergency, current, places, switching, switchTo, notFound, adopt],
  )
  return (
    <TenantContext.Provider value={state}>
      <QueryClientProvider client={client}>
        {/* One tree for each organization: a query that lived under another organization's client would keep it. */}
        <Fragment key={current}>
          {herePlace && emergency && (
            <EmergencyBanner org={herePlace.name} until={emergency.until} onLeave={() => enter(HOME_TENANT)} />
          )}
          {herePlace?.verify && !emergency && (lookup.pending || lookup.tenant) ? (
            <PageFallback />
          ) : herePlace?.verify && !emergency && lookup.failed ? (
            // Where the space is could not be asked: the space may be another place's, so the person is not asked to
            // verify for this one; the error, and a way to ask again.
            <ErrorState message={lookup.failed.message} onRetry={lookup.retry} />
          ) : herePlace?.verify && !emergency ? (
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
        </Fragment>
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
