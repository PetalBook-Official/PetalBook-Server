// The organization in the browser's address (docs/api.md, "The current organisation"): `/o/{slug}/…` for an
// organization's pages, `/` and the other plain paths for the personal home, and `/s/{space}` for a space, which
// decides its own organization.
//
// The app's routes know none of it: the router's location is the path without `/o/{slug}`, whatever the address says,
// so every link, `navigate()` and test of a page stays as it is. The address is made at the edge, by the history the
// router is created on (createOrgRouter): it takes `/o/{slug}` off what it reads (a reload, back and forward, a link
// opened in a new tab) and puts it on what the router writes, for the organization the tab is in. Who decides which
// organization that is, is TenantProvider: it reads the address (addressSlug) and tells the history what to write
// (writeAddressOrg).

import {
  UNSAFE_createBrowserHistory as createBrowserHistory,
  UNSAFE_createRouter as createRouter,
  UNSAFE_defaultMapRouteProperties as defaultMapRouteProperties,
  parsePath,
  type Location,
  type Path,
  type RouteObject,
  type To,
} from 'react-router'

const PREFIX = /^\/o\/([^/]+)(\/.*)?$/
// The pages outside the app, which belong to no organization (sign-in, registration, invitations, the server's own
// authorization pages): their addresses never carry one.
const OUTSIDE = /^\/(login|setup|invite|register|forgot|reset-password|verify-email|oauth|as)(\/|$)/

// The organization's slug and the path inside the app, from an address's path: `/o/acme/s/x` is `acme` and `/s/x`.
// The path inside is always one of this site: `/o/x//host` is `/host` (the slashes at its start are folded into one),
// and one that starts with a backslash (`/o/x/\\host`, which the browser reads as `//host`) is `/`. A path starting
// with `//` would be another site's address, which the history refuses to write (the tab would be left blank).
export function parseAddress(pathname: string): { slug: string | null; path: string } {
  const m = PREFIX.exec(pathname)
  if (!m) return { slug: null, path: pathname }
  let slug: string
  try {
    slug = decodeURIComponent(m[1])
  } catch {
    slug = m[1]
  }
  return { slug, path: insidePath(m[2]) }
}

// The path after `/o/{slug}`, made one of this site.
function insidePath(rest: string | undefined): string {
  if (!rest) return '/'
  const path = rest.replace(/^\/{2,}/, '/')
  return path.startsWith('/\\') ? '/' : path
}

// Whether an address's path names an organization and has, inside it, a path of another site (`/o/x//host`).
export function hasForeignInside(pathname: string): boolean {
  const rest = PREFIX.exec(pathname)?.[2]
  return rest !== undefined && (rest.startsWith('//') || rest.startsWith('/\\'))
}

// The address of a path inside the app, in an organization (the personal home: the path itself).
export function addressFor(slug: string | null | undefined, path: string): string {
  if (!slug || !path.startsWith('/') || path.startsWith('//')) return path
  // Already an address of an organization (a path taken from the browser's address): not twice.
  if (PREFIX.test(path)) return path
  return `/o/${encodeURIComponent(slug)}${path}`
}

// The organization the browser's address names now: its slug, or null when it names none.
export function addressSlug(): string | null {
  return typeof window === 'undefined' ? null : parseAddress(window.location.pathname).slug
}
// The browser's address, as the router sees it only with `/o/{slug}` on: for a place to come back to.
export function browserAddress(): string {
  return typeof window === 'undefined' ? '/' : window.location.pathname + window.location.search
}

// Whether the tab has been in the app for a moment: its first address may name no organization and still be an
// organization's (a plain link, a bookmark), and then the one the server remembers is meant; any address after that
// which names none is the personal home's, since the router writes the organization on every one it makes.
let settled = false
export const addressSettled = (): boolean => settled
export function settleAddress(on: boolean): void {
  settled = on
}

// The organization the router writes on the addresses it makes from now on (null: the personal home's).
let writing: string | null = null
export function writeAddressOrg(slug: string | null): void {
  writing = slug
}

const withOrg = <T extends To>(to: T): T => {
  if (writing === null) return to
  const path: Partial<Path> = typeof to === 'string' ? parsePath(to) : to
  if (!path.pathname?.startsWith('/') || OUTSIDE.test(path.pathname)) return to
  const pathname = addressFor(writing, path.pathname)
  if (typeof to === 'string') return `${pathname}${path.search ?? ''}${path.hash ?? ''}` as T
  return { ...(to as Partial<Path>), pathname } as T
}

// (A path that starts with `//` and names no organization is folded too: the router would write it back as it holds
// it, and the browser reads such a path as another site's.)
const without = <L extends Pick<Location, 'pathname'>>(loc: L): L => {
  const { slug, path } = parseAddress(loc.pathname)
  if (slug !== null) return { ...loc, pathname: path }
  return loc.pathname.startsWith('//') ? { ...loc, pathname: loc.pathname.replace(/^\/{2,}/, '/') } : loc
}

// The history of the browser, seen without `/o/{slug}`. What the router pushes is its own location, and the address
// is its mask (the router's own way of showing another address than the location it holds).
export function createOrgHistory(window?: Window) {
  const base = createBrowserHistory({ window })
  const masked = (to: Location | To): Location | To => {
    if (typeof to === 'string' || !('key' in to)) return to
    const mask = withOrg({ pathname: to.pathname, search: to.search, hash: to.hash })
    return mask.pathname === to.pathname ? to : { ...to, mask }
  }
  return {
    get action() {
      return base.action
    },
    get location() {
      return without(base.location)
    },
    listen: (fn: Parameters<typeof base.listen>[0]) => base.listen((u) => fn({ ...u, location: without(u.location) })),
    createHref: (to: To) => base.createHref(withOrg(to)),
    createURL: base.createURL,
    encodeLocation: base.encodeLocation,
    push: (to: Location | To, state?: unknown) => base.push(masked(to) as Location, state),
    replace: (to: Location | To, state?: unknown) => base.replace(masked(to) as Location, state),
    go: base.go,
  } as ReturnType<typeof createBrowserHistory>
}

// The app's router on the browser, with the organization in its addresses.
export function createOrgRouter(routes: RouteObject[]) {
  return createRouter({
    history: createOrgHistory(),
    routes,
    mapRouteProperties: defaultMapRouteProperties,
  }).initialize()
}
