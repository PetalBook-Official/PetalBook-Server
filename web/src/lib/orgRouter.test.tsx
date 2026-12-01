// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { Outlet, RouterProvider, useLocation, useParams, type RouteObject } from 'react-router'
import { StripOrgAddress } from '@/components/layout/TenantProvider'
import { createOrgRouter, writeAddressOrg } from './orgAddress'

// The router the app runs on (createOrgRouter), on the browser's history (jsdom's): what its routes see of an address
// that names an organization, and what it writes back.

let root: Root | undefined
let host: HTMLElement | undefined
afterEach(async () => {
  if (root) await act(async () => root!.unmount())
  host?.remove()
  root = host = undefined
  writeAddressOrg(null)
  window.history.replaceState(null, '', '/')
})

// Every location and space the routes were shown, in order.
function scene() {
  const seen: string[] = []
  const spaces: string[] = []
  function Layout() {
    seen.push(useLocation().pathname)
    return <Outlet />
  }
  function Space() {
    spaces.push(useParams().space ?? '')
    return <p data-testid="space">space</p>
  }
  const routes: RouteObject[] = [
    {
      element: <Layout />,
      children: [
        { path: 'o/*', element: <StripOrgAddress /> },
        { path: 's/:space', element: <Space /> },
        { path: '*', element: <p data-testid="other">other</p> },
      ],
    },
  ]
  return { seen, spaces, routes }
}

async function boot(at: string, routes: RouteObject[]) {
  window.history.replaceState(null, '', at)
  const router = createOrgRouter(routes)
  host = document.createElement('div')
  document.body.appendChild(host)
  root = createRoot(host)
  await act(async () => root!.render(<RouterProvider router={router} />))
  return router
}

describe('the routes under an address that names an organization', () => {
  it('see the path inside from the first render, and the address is not written again', async () => {
    const { seen, spaces, routes } = scene()
    const before = window.history.length
    const router = await boot('/o/acme/s/x', routes)
    // Nothing of `/o/acme` ever reached a route: not even the one that would take it off.
    expect(seen).not.toHaveLength(0)
    expect(new Set(seen)).toEqual(new Set(['/s/x']))
    expect(spaces.every((s) => s === 'x')).toBe(true)
    expect(host!.querySelector('[data-testid="space"]')).not.toBeNull()
    // The router went nowhere: the address it started on is the one it shows, with no hop in between.
    expect(router.state.historyAction).toBe('POP')
    expect(window.location.pathname).toBe('/o/acme/s/x')
    expect(window.history.length).toBe(before)
  })

  it('an address `/o/{slug}//host` opened as it is (a reload, a pasted link) is a path of this site to the routes', async () => {
    const { seen, routes } = scene()
    const router = await boot('/o/x//evil.example', routes)
    expect(seen.length).toBeGreaterThan(0)
    for (const p of seen) expect(p.startsWith('//'), p).toBe(false)
    expect(router.state.location.pathname).toBe('/evil.example')
    expect(host!.textContent).toBe('other')
  })

  it('an in-app link to `/o/{slug}//host` stays on this site', async () => {
    const { routes } = scene()
    const router = await boot('/', routes)
    const origin = window.location.origin
    for (const to of ['/o/x//evil.example', '/o/x///evil.example/a']) {
      await act(async () => {
        await router.navigate(to)
      })
      await act(async () => new Promise((r) => setTimeout(r, 20)))
      expect(window.location.origin).toBe(origin)
      expect(window.location.pathname.startsWith('//')).toBe(false)
      // The tab shows the app (the path inside), not a blank page.
      expect(host!.textContent).toBe('other')
      expect(router.state.location.pathname.startsWith('//')).toBe(false)
    }
  })
})

describe('an address whose path starts with two slashes', () => {
  // `https://site//other.example` is this site's address with the path `//other.example`. Held as it stands, the
  // router would write it back on its next navigation, where the browser reads it as another site's.
  it('is seen by the routes as a path of this site, and never written back as another site', async () => {
    const s = scene()
    await boot(`${window.location.origin}//other.example/x`, s.routes)
    expect(s.seen.every((p) => !p.startsWith('//'))).toBe(true)
    expect(s.seen.at(-1)).toBe('/other.example/x')
  })
})
