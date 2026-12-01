import { createContext, useCallback, useContext, useMemo, useState, type ReactNode } from 'react'
import { useNavigate } from 'react-router'
import { QueryClientProvider, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { api } from '@/api/client'
import { keys, useSession } from '@/api/hooks'
import { adoptCurrentTenantId, HOME_TENANT } from '@/lib/currentTenant'
import { mainClientOf, tenantClient } from '@/lib/tenantClient'
import { viewAsId } from '@/lib/viewAs'
import { t } from '@/i18n'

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
}

interface TenantState {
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
  return useContext(TenantContext) ?? { current: HOME_TENANT, places: [], switching: false, switchTo: () => undefined }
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
      .map((o) => ({ id: o.id, slug: o.slug, name: o.name, home: false }))
      .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id))
    return [{ id: HOME_TENANT, slug: '', name: t.tenantSwitcher.home, home: true }, ...orgs]
  }, [user.tenants])

  // The tab's own choice while it is still one of the person's places, else the one the server says (their last
  // choice, or the organisation they administer). Set before the children render: their requests carry it.
  const known = (id: string | null | undefined) => id != null && places.some((p) => p.id === id)
  const current = known(chosen) ? chosen! : known(user.current) ? user.current! : HOME_TENANT
  adoptCurrentTenantId(current)
  const client = useMemo(() => tenantClient(main, user.id, current), [main, user.id, current])

  const switchTo = useCallback(
    (id: string) => {
      if (id === current || switching || !places.some((p) => p.id === id)) return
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
    [current, switching, places, client, main, navigate],
  )

  const state = useMemo(() => ({ current, places, switching, switchTo }), [current, places, switching, switchTo])
  return (
    <TenantContext.Provider value={state}>
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    </TenantContext.Provider>
  )
}
