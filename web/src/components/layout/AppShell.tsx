import { useEffect, useState } from 'react'
import { Outlet, useLocation } from 'react-router'
import { SidebarInset, SidebarProvider, useSidebar } from '@/components/ui/sidebar'
import { ErrorBoundary } from '@/components/ErrorBoundary'
import { FileOpsProvider } from '@/components/files/FileOps'
import { SearchDialogProvider } from '@/components/search/SearchDialog'
import { OnboardingHost } from '@/components/onboarding/OnboardingHost'
import { BrowserNotifier } from '@/components/notifications/BrowserNotifier'
import { AppSidebar } from './AppSidebar'
import { QuickCaptureProvider } from './QuickCapture'
import { NotFoundPage } from '@/pages/NotFoundPage'
import { useTenant } from './TenantProvider'
import { OfflineBanner, OfflineSync } from './OfflineSync'
import { viewAsId } from '@/lib/viewAs'
import { useWidthClass } from '@/hooks/use-width-class'
import { MainWidthProvider } from '@/hooks/use-main-width'
import { rememberSidebar, sidebarOpenAt } from '@/lib/sidebarMemory'

// On a phone the sidebar is a drawer; it should close once a destination is picked.
function CloseMobileOnNavigate() {
  const { setOpenMobile } = useSidebar()
  const { pathname, search } = useLocation()
  useEffect(() => setOpenMobile(false), [pathname, search, setOpenMobile])
  return null
}

export function AppShell() {
  // The administration has a sidebar of its own, in place of the app's.
  const inAdmin = useLocation().pathname.startsWith('/admin')
  // An emergency proof opens the administration only: nothing that reads spaces, notifications or copies is started.
  const { emergency: proof, notFound } = useTenant()
  const emergency = proof !== null
  // Beside the page the sidebar is open on a desktop and collapsed on a tablet, until the person chooses at that
  // width (lib/sidebarMemory); crossing from one width class to another takes the other class's state.
  const cls = useWidthClass()
  const [main, setMain] = useState<HTMLElement | null>(null)
  const [open, setOpen] = useState(() => sidebarOpenAt(cls))
  const [seen, setSeen] = useState(cls)
  if (seen !== cls) {
    setSeen(cls)
    setOpen(sidebarOpenAt(cls))
  }
  return (
    <SidebarProvider
      open={open}
      onOpenChange={(next) => {
        rememberSidebar(cls, next)
        setOpen(next)
      }}
    >
      <QuickCaptureProvider>
        <SearchDialogProvider>
          <FileOpsProvider>
            <CloseMobileOnNavigate />
            {/* None of these in a view as a person: the copies on the device, the notices and the tour are the
                administrator's own, or the person's (lib/viewAs). */}
            {viewAsId() === null && !emergency && (
              <>
                <OfflineSync />
                <BrowserNotifier />
                <OnboardingHost />
              </>
            )}
            {!inAdmin && <AppSidebar />}
            {/* The page is a container: what is inside it follows its own width, not the screen's. */}
            <SidebarInset ref={setMain} className="@container/main min-w-0">
              <MainWidthProvider el={main}>
                <OfflineBanner />
                <ErrorBoundary>
                  {/* An address of an organization that is not the person's: the ordinary page, and nothing else. */}
                  {notFound ? <NotFoundPage /> : <Outlet />}
                </ErrorBoundary>
              </MainWidthProvider>
            </SidebarInset>
          </FileOpsProvider>
        </SearchDialogProvider>
      </QuickCaptureProvider>
    </SidebarProvider>
  )
}
