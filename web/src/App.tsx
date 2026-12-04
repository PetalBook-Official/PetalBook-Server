import { lazy, Suspense, useEffect, useState, type ReactNode } from 'react'
import { Navigate, Outlet, RouterProvider, useLocation } from 'react-router'
import { MutationCache, QueryCache, QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ThemeProvider } from '@/providers/theme'
import { Toaster } from '@/components/ui/sonner'
import { TooltipProvider } from '@/components/ui/tooltip'
import { toast } from 'sonner'
import { ApiError, onForbidden, onHold, onSignedOut, onSpaceAccess, onUnavailable, onViewAsEnded } from '@/api/client'
import { keys, lastSpace, refreshSpaceAccess, useSession, useSpaces } from '@/api/hooks'
import { AdminGate } from '@/components/admin/AdminGate'
import { SpaceGate } from '@/components/layout/SpaceGate'
import type { SessionInfo } from '@/api/types'
import { AppShell } from '@/components/layout/AppShell'
import { ErrorState, PageFallback } from '@/components/common'
import { FolderList, RecentList, SearchList, TagList } from '@/pages/Lists'
import { NotFoundPage } from '@/pages/NotFoundPage'
import { RememberAccount } from '@/components/auth/RememberAccount'
import { ReverifyHost } from '@/components/auth/ReverifyDialog'
import { signedOutUrl } from '@/lib/auth'
import { browserAddress, createOrgRouter } from '@/lib/orgAddress'
import { refreshFeaturesOnRefusal } from '@/lib/features'
import { activeTenantClient } from '@/lib/tenantClient'
import { StripOrgAddress, TenantProvider } from '@/components/layout/TenantProvider'
import { installSyncedPrefs } from '@/lib/syncedPrefs'
import { t } from '@/i18n'
import { ViewAsBanner, ViewAsEnded } from '@/components/viewas/Banner'
import { ScopedBanner } from '@/components/organizations/ScopedBanner'
import { viewAsId } from '@/lib/viewAs'

// The editor drags in Tiptap, ProseMirror and the Markdown pipeline; the list
// views do not need any of it, so it loads only when a page is opened. The
// pages around signing in and the account are rarely visited and load on
// their own as well.
const PageEditor = lazy(() => import('@/pages/PageEditor'))
const LoginPage = lazy(() => import('@/pages/auth/LoginPage'))
const SsoEntryPage = lazy(() => import('@/pages/auth/SsoEntryPage'))
const SetupPage = lazy(() => import('@/pages/auth/SetupPage'))
const InvitePage = lazy(() => import('@/pages/auth/InvitePage'))
const MailPage = (
  name:
    | 'RegisterPage'
    | 'RegisterConfirmPage'
    | 'RegisterWaitingPage'
    | 'VerifyEmailPage'
    | 'ForgotPage'
    | 'ResetPasswordPage',
) => lazy(() => import('@/pages/auth/MailPages').then((m) => ({ default: m[name] })))
const RegisterPage = MailPage('RegisterPage')
const RegisterConfirmPage = MailPage('RegisterConfirmPage')
const RegisterWaitingPage = MailPage('RegisterWaitingPage')
const VerifyEmailPage = MailPage('VerifyEmailPage')
const ForgotPage = MailPage('ForgotPage')
const ResetPasswordPage = MailPage('ResetPasswordPage')
const HeldPage = lazy(() => import('@/pages/auth/HeldPage'))
const PasswordChangePage = lazy(() => import('@/pages/auth/PasswordChangePage'))
const ConsentPage = lazy(() => import('@/pages/auth/ConsentPage'))
const SettingsRoute = lazy(() => import('@/components/settings/SettingsRoute'))
const ImportPage = lazy(() => import('@/pages/ImportPage'))
const CheckPage = lazy(() => import('@/pages/CheckPage'))
const TagsPage = lazy(() => import('@/pages/TagsPage'))
const NotificationsPage = lazy(() => import('@/components/notifications/NotificationsPage'))
// The home page of a space: the default landing, in a chunk of its own so the lists do not carry it.
const HomePage = lazy(() => import('@/components/home/HomePage'))

// The person's own preferences (table columns and widths, the tour) live in their personal space: this is the store the
// screens read them from, in place of the one that only knows this browser (see lib/syncedPrefs.ts).
const prefs = installSyncedPrefs()

// The most the first screen waits for the person's file: past it the browser's own copy is used, and the file is
// merged in when it comes.
const PREFS_WAIT_MS = 1200

// Reads the person's file once, before the pages that read their preferences are shown.
function PrefsGate({ userId, children }: { userId: string; children: ReactNode }) {
  // A view as a person reads nothing of the person's own: the browser's copy is used, and nothing is written back.
  const viewing = viewAsId() !== null
  const [ready, setReady] = useState(viewing || prefs.status().hydrated)
  useEffect(() => {
    if (viewing) return
    let live = true
    const done = () => live && setReady(true)
    const wait = setTimeout(done, PREFS_WAIT_MS)
    void prefs.hydrate(userId).finally(() => {
      clearTimeout(wait)
      done()
    })
    return () => {
      live = false
      clearTimeout(wait)
    }
  }, [userId, viewing])
  return ready ? children : <PageFallback />
}

const later = (el: ReactNode) => <Suspense fallback={<PageFallback />}>{el}</Suspense>

// A request refused with 403 feature_off means what is on screen is out of date: the features are read again, and what
// needs the feature goes away.
export const queryClient: QueryClient = new QueryClient({
  queryCache: new QueryCache({ onError: (e) => refreshFeaturesOnRefusal(queryClient, e) }),
  mutationCache: new MutationCache({ onError: (e) => refreshFeaturesOnRefusal(queryClient, e) }),
  defaultOptions: {
    queries: {
      // A query is not held back while the browser says it is offline: the request is made and fails with its own
      // error, which the page shows.
      networkMode: 'always',
      refetchOnWindowFocus: false,
      // A 4xx will not get better by asking again.
      retry: (count, error) => !(error instanceof ApiError && error.status >= 400 && error.status < 500) && count < 2,
    },
  },
})

// In accounts mode nothing but the sign-in pages is shown without a session:
// the first run goes to setup, everyone else to sign in, with the path to come
// back to. The session is fetched once and cached; a 401 anywhere flips it to
// signed out (see below), which lands here and sends the person to sign in. The
// editor's drafts are in the browser's storage and are not touched by any of it.
function AuthGate() {
  const session = useSession()
  useLocation()
  if (session.isPending) return <PageFallback />
  // A tab that views the app as a person shows the person's app under the view's banner, or that the view is over.
  if (viewAsId() !== null) {
    const view = session.data?.viewAs
    const person = session.data?.user
    if (view && person)
      return (
        <PrefsGate key={person.id} userId={person.id}>
          <ViewAsBanner view={view} user={person.id} name={person.name} />
          <Outlet />
        </PrefsGate>
      )
    // A session without the view (the server does not know it) or the view's refusal; a failure to reach the server
    // is shown as any other below.
    if (session.data || (session.error instanceof ApiError && session.error.code === 'view_as_ended'))
      return <ViewAsEnded />
  }
  // Only when there is nothing to go on: a failed refresh in the background
  // (offline for a moment) must not take away the page someone is typing in.
  if (session.isError && !session.data)
    return (
      <ErrorState
        message={t.fmt.labelled(t.auth.loadFailed, session.error.message)}
        onRetry={() => void session.refetch()}
      />
    )
  const s = session.data
  if (s.mode === 'accounts') {
    if (s.setup) return <Navigate to="/setup" replace />
    if (!s.user) return <Navigate to={signedOutUrl(browserAddress())} replace />
    // A person who must have a passkey and has none: nothing but the page to set one up.
    if (s.hold === 'passkey') return later(<HeldPage />)
    // A person who signed in with a temporary password: nothing but the page to choose their own.
    if (s.hold === 'password') return later(<PasswordChangePage />)
  }
  // A session for one organization only says so above everything (its refusals elsewhere are not errors to show).
  const scoped = s.user?.scoped ? (s.user.tenants?.find((x) => x.id === s.user?.scoped)?.name ?? '') : ''
  return (
    <PrefsGate key={s.user?.id ?? 'local'} userId={s.user?.id ?? 'local'}>
      {s.user?.scoped && <ScopedBanner org={scoped} />}
      {/* What the tab reads is the current organization's (its own cache; every request names it). */}
      <TenantProvider>
        <Outlet />
      </TenantProvider>
    </PrefsGate>
  )
}

// `/` goes to the space used last, or the first one.
function ToLastSpace() {
  const spaces = useSpaces()
  const { search, hash } = useLocation()
  if (spaces.isPending) return <PageFallback />
  if (spaces.isError && !spaces.data)
    return <ErrorState message={spaces.error.message} onRetry={() => void spaces.refetch()} />
  const list = spaces.data.spaces
  const last = lastSpace()
  const space = list.find((s) => s.id === last) ?? list[0]
  if (!space) return <NotFoundPage message={t.editor.spaceMissing} />
  return <Navigate to={`/s/${encodeURIComponent(space.id)}${search}${hash}`} replace />
}

// The sign-in page sends the person back to `/oauth/authorize?...`, an address of
// the server (an MCP client sent the browser there, and the server needed a
// session first). Now there is one: ask the server again, with a page load.
function ToTheServer() {
  const { pathname, search } = useLocation()
  useEffect(() => window.location.replace(pathname + search), [pathname, search])
  return <PageFallback />
}

// `/as/<id>` reached inside the app (the console opens it in a new tab, where it is read before the app starts): a load
// of the address lets that happen.
function ToViewAs() {
  const { pathname } = useLocation()
  useEffect(() => window.location.replace(pathname), [pathname])
  return <PageFallback />
}

// useBlocker (leave-with-unsaved-text guard) needs a data router. Its addresses carry the organization the tab is in
// (`/o/{slug}/…`, lib/orgAddress): the routes below are the app's own, the same in every organization.
const router = createOrgRouter([
  { path: 'login', element: later(<LoginPage />) },
  { path: 'login/sso', element: later(<SsoEntryPage />) },
  { path: 'setup', element: later(<SetupPage />) },
  { path: 'invite', element: later(<InvitePage />) },
  { path: 'register', element: later(<RegisterPage />) },
  { path: 'register/confirm', element: later(<RegisterConfirmPage />) },
  { path: 'register/waiting', element: later(<RegisterWaitingPage />) },
  { path: 'verify-email', element: later(<VerifyEmailPage />) },
  { path: 'forgot', element: later(<ForgotPage />) },
  { path: 'reset-password', element: later(<ResetPasswordPage />) },
  { path: 'oauth/authorize', element: <ToTheServer /> },
  { path: 'as/:id', element: <ToViewAs /> },
  {
    element: <AuthGate />,
    children: [
      // The page an MCP client sends the person to; no app around it.
      { path: 'oauth/consent', element: later(<ConsentPage />) },
      // An address of an organization that the router was given whole (the sign-in page sends the person back to one):
      // the organization is taken off it, and the app goes on at the path inside.
      { path: 'o/*', element: <StripOrgAddress /> },
      {
        element: <AppShell />,
        children: [
          { index: true, element: <ToLastSpace /> },
          // The settings dialog. `/settings` with no section picks the first one.
          { path: 'settings/:section?', element: later(<SettingsRoute />) },
          // The full page of the notification centre; on a phone it is where the bell goes.
          { path: 'notifications', element: later(<NotificationsPage />) },
          { path: 'admin/*', element: <AdminGate /> },
          {
            path: 's/:space',
            element: <SpaceGate />,
            children: [
              { index: true, element: later(<HomePage />) },
              { path: 'recent', element: <RecentList /> },
              { path: 'f/*', element: <FolderList /> },
              { path: 't/*', element: <TagList /> },
              { path: 'tags', element: later(<TagsPage />) },
              { path: 'search', element: <SearchList /> },
              { path: 'import', element: later(<ImportPage />) },
              { path: 'check', element: later(<CheckPage />) },
              { path: 'p/:id', element: later(<PageEditor />) },
              { path: '*', element: <NotFoundPage /> },
            ],
          },
          { path: '*', element: <NotFoundPage /> },
        ],
      },
    ],
  },
])

export default function App() {
  // A view as a person that the server says is over takes the tab's place (lib/viewAs).
  const [viewEnded, setViewEnded] = useState(false)
  useEffect(() => onViewAsEnded(() => setViewEnded(true)), [])
  // A refused origin makes every request fail the same way; one notice that
  // stays until the page is reloaded says why.
  useEffect(() => onForbidden((message) => void toast.error(message, { id: 'forbidden', duration: Infinity })), [])
  // The first 401 (the client reports it once) marks the session as gone.
  useEffect(
    () =>
      onSignedOut((endedReason) => {
        void prefs.reset()
        // The sign-in page says why from the session it is given.
        queryClient.setQueryData<SessionInfo>(keys.session, (prev) => prev && { ...prev, user: null, endedReason })
      }),
    [],
  )
  // Every request answers 403 `passkey_required` while the session is held: the session says so from then on.
  useEffect(
    () =>
      onHold((hold) => {
        queryClient.setQueryData<SessionInfo>(keys.session, (prev) => prev && { ...prev, hold })
      }),
    [],
  )
  // A request refused because the space was switched off, or the person's role
  // no longer allows it, or a space that is not there: the list says so too, once it
  // is read again (and the space an administrator is viewing, which the list lacks).
  useEffect(
    () =>
      onSpaceAccess((space, notFound) => void refreshSpaceAccess(activeTenantClient() ?? queryClient, space, notFound)),
    [],
  )
  // A write refused because the remote cannot be reached says the sync state
  // changed: look again, so the indicator by the space name is not out of date.
  useEffect(
    () =>
      onUnavailable(() => {
        const qc = activeTenantClient() ?? queryClient
        void qc.invalidateQueries({ queryKey: keys.spaces })
        void qc.invalidateQueries({
          predicate: (q) => q.queryKey[0] === 'space' && q.queryKey[2] === 'remote',
        })
      }),
    [],
  )
  return (
    <ThemeProvider>
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <RememberAccount />
          <ReverifyHost />
          {viewEnded ? <ViewAsEnded /> : <RouterProvider router={router} />}
          <Toaster position="bottom-right" />
        </TooltipProvider>
      </QueryClientProvider>
    </ThemeProvider>
  )
}
