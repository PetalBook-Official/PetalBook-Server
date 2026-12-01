// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { addressFor, createOrgHistory, parseAddress, writeAddressOrg } from './orgAddress'

afterEach(() => writeAddressOrg(null))

describe('the organization in an address', () => {
  it('is taken off a path, and put on one', () => {
    expect(parseAddress('/o/acme/s/x/p/1')).toEqual({ slug: 'acme', path: '/s/x/p/1' })
    expect(parseAddress('/o/acme')).toEqual({ slug: 'acme', path: '/' })
    expect(parseAddress('/s/x')).toEqual({ slug: null, path: '/s/x' })
    expect(parseAddress('/o/')).toEqual({ slug: null, path: '/o/' })
    expect(addressFor('acme', '/s/x?q=1')).toBe('/o/acme/s/x?q=1')
    expect(addressFor('acme', '/o/globex/s/x')).toBe('/o/globex/s/x')
    expect(addressFor(null, '/s/x')).toBe('/s/x')
    expect(addressFor('acme', '//evil.example')).toBe('//evil.example')
  })

  it('is written by the history for the organization the tab is in, and never on the pages outside the app', () => {
    const h = createOrgHistory()
    writeAddressOrg('acme')
    expect(h.createHref({ pathname: '/settings', search: '?a=1', hash: '' })).toBe('/o/acme/settings?a=1')
    expect(h.createHref('/login')).toBe('/login')
    expect(h.createHref('/oauth/consent?req=1')).toBe('/oauth/consent?req=1')
    writeAddressOrg(null)
    expect(h.createHref('/settings')).toBe('/settings')
  })
})
