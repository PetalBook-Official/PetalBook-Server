import { useState } from 'react'
import { Building2, Check, ChevronsUpDown, House, Lock } from 'lucide-react'
import { Sheet, SheetContent, SheetHeader, SheetTitle } from '@/components/ui/sheet'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { useIsMobile } from '@/hooks/use-mobile'
import { t } from '@/i18n'
import { cn } from 'cn'
import { useTenant, type Place } from './TenantProvider'

// Past this many places the sheet has a search box.
const SEARCH_FROM = 8

const Mark = ({ place }: { place: Place }) =>
  place.home ? <House className="size-4 shrink-0" /> : <Building2 className="size-4 shrink-0" />

// An organization that asks more of the session than it has proved (its single sign-on, a passkey): a lock, and
// "Verification needed". Choosing it opens the verification step (TenantProvider), not the organization.
const Locked = () => (
  <span className="flex shrink-0 items-center gap-1 text-xs text-muted-foreground" data-slot="place-lock">
    <Lock className="size-3.5" aria-hidden />
    {t.tenantSwitcher.locked}
  </span>
)

// The organization the app acts in, at the top of the sidebar: the personal home and the organizations the person is
// in. Hidden while there is only one place. On a phone it opens as a full-height sheet with 44px rows (and a search
// box past SEARCH_FROM places); elsewhere as a menu. An organization's own address is the web part's last PR.
export function TenantSwitcher() {
  const { current, places, switching, switchTo } = useTenant()
  const mobile = useIsMobile()
  const [open, setOpen] = useState(false)
  if (places.length < 2) return null
  const here = places.find((p) => p.id === current) ?? places[0]
  const label = t.fmt.labelled(t.tenantSwitcher.label, here.name)
  const trigger =
    'flex min-h-9 w-full min-w-0 items-center gap-2 rounded-md px-2 text-left text-sm font-medium outline-none hover:bg-sidebar-accent focus-visible:ring-2 focus-visible:ring-ring/50 disabled:opacity-60'
  const face = (
    <>
      <Mark place={here} />
      <span className="min-w-0 flex-1 truncate">{here.name}</span>
      <ChevronsUpDown className="size-3.5 shrink-0 text-muted-foreground" />
    </>
  )
  if (mobile) {
    return (
      <>
        <button
          type="button"
          aria-label={label}
          aria-haspopup="dialog"
          disabled={switching}
          className={trigger}
          data-slot="tenant-switcher"
          onClick={() => setOpen(true)}
        >
          {face}
        </button>
        <Sheet open={open} onOpenChange={setOpen}>
          <SheetContent
            side="bottom"
            className="data-[side=bottom]:h-dvh data-[side=bottom]:max-h-dvh"
            aria-label={t.tenantSwitcher.title}
          >
            <SheetHeader>
              <SheetTitle>{t.tenantSwitcher.title}</SheetTitle>
            </SheetHeader>
            <PlaceList
              places={places}
              current={current}
              onPick={(id) => {
                setOpen(false)
                switchTo(id)
              }}
            />
          </SheetContent>
        </Sheet>
      </>
    )
  }
  return (
    <DropdownMenu>
      <DropdownMenuTrigger aria-label={label} disabled={switching} className={trigger} data-slot="tenant-switcher">
        {face}
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="max-w-[min(24rem,calc(100vw-1rem))] min-w-56">
        <DropdownMenuRadioGroup value={current} onValueChange={(v) => switchTo(String(v))}>
          {places.map((p) => (
            <DropdownMenuRadioItem key={p.id} value={p.id}>
              <Mark place={p} />
              <span className="min-w-0 flex-1 truncate">{p.name}</span>
              {p.home && <span className="text-xs text-muted-foreground">{t.tenantSwitcher.homeNote}</span>}
              {p.verify && p.verify.code !== 'emergency_scope' && <Locked />}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

// The rows of the sheet: 44px tall, with a search box once there are many.
export function PlaceList({
  places,
  current,
  onPick,
}: {
  places: Place[]
  current: string
  onPick: (id: string) => void
}) {
  const [query, setQuery] = useState('')
  const q = query.trim().toLocaleLowerCase()
  const shown = q ? places.filter((p) => p.name.toLocaleLowerCase().includes(q) || p.slug.includes(q)) : places
  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2 px-4 pb-4">
      {places.length > SEARCH_FROM && (
        <input
          type="search"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder={t.tenantSwitcher.search}
          aria-label={t.tenantSwitcher.search}
          className="h-11 w-full rounded-lg border border-input bg-background px-3 text-base outline-none focus-visible:ring-3 focus-visible:ring-ring/50"
        />
      )}
      <ul className="min-h-0 flex-1 overflow-y-auto" role="listbox" aria-label={t.tenantSwitcher.title}>
        {shown.map((p) => (
          <li key={p.id} role="option" aria-selected={p.id === current}>
            <button
              type="button"
              onClick={() => onPick(p.id)}
              className={cn(
                'flex min-h-11 w-full min-w-0 items-center gap-3 rounded-lg px-3 text-left text-base outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring/50',
                p.id === current && 'font-medium',
              )}
            >
              <Mark place={p} />
              <span className="min-w-0 flex-1 truncate">{p.name}</span>
              {p.home && <span className="shrink-0 text-xs text-muted-foreground">{t.tenantSwitcher.homeNote}</span>}
              {p.verify && p.verify.code !== 'emergency_scope' && <Locked />}
              {p.id === current && <Check className="size-4 shrink-0" aria-label={t.tenantSwitcher.current} />}
            </button>
          </li>
        ))}
        {shown.length === 0 && <li className="px-3 py-4 text-sm text-muted-foreground">{t.tenantSwitcher.noMatch}</li>}
      </ul>
    </div>
  )
}
