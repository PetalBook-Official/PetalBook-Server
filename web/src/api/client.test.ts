// The API client against the fixture server, which answers as docs/api.md says. What the real server refuses is declared
// where a test needs it, with `fx.fail`.

import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import {
  api as accountApi,
  ApiError,
  forbiddenMessage,
  isSignedOut,
  listParamsToQuery,
  markSignedIn,
  onForbidden,
  onSignedOut,
  onSpaceAccess,
  spaceApi,
} from './client'
import { adminApi } from './admin'
import { fixtureFetch } from './fixtures/fetch'
import { MOCK_ADMIN } from './fixtures/data/people'
import { createFixtureServer, type FixtureServer } from './fixtures/server'
import { ENDED_REASONS } from './types'

// Everything of a space, for the default one, next to the endpoints that are not in a space.
const api = { ...accountApi, ...spaceApi('default') }
let fx: FixtureServer
let calls: { method: string; url: string; body?: string; init?: RequestInit }[]
const realFetch = globalThis.fetch
const NOW = Date.parse('2026-11-21T08:30:00Z')

// `fetch` over a fixture server that notes every request it is given.
const noting = (server: FixtureServer): typeof fetch => {
  const through = fixtureFetch(server)
  return (input, init) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.pathname + input.search : input.url
    calls.push({
      method: init?.method ?? 'GET',
      url,
      body: typeof init?.body === 'string' ? init.body : undefined,
      init,
    })
    return through(input, init)
  }
}

beforeEach(() => {
  fx = createFixtureServer({ now: () => NOW })
  calls = []
  globalThis.fetch = noting(fx)
})
afterEach(() => {
  globalThis.fetch = realFetch
})

describe('listing query', () => {
  it('builds the query string', () => {
    expect(listParamsToQuery({})).toBe('')
    expect(
      listParamsToQuery({
        folder: '',
        recursive: true,
        tag: ['a', 'b c'],
        q: '栀子',
        sort: '-title',
        limit: 20,
        cursor: 'x',
      }),
    ).toBe(
      '?folder=&recursive=true&tag=a&tag=b+c&q=%E6%A0%80%E5%AD%90&sort=-title&limit=20&cursor=x'.replace(
        '%E6%A0%80%E5%AD%90',
        encodeURIComponent('栀子'),
      ),
    )
  })
})

describe('transport', () => {
  it('sends a JSON content type on every write, none on reads', async () => {
    await api.tags()
    await api.createFolder('x/y')
    await api.reindex()
    const headers = (i: number) => calls[i].init?.headers as Record<string, string>
    expect(headers(0)['Content-Type']).toBeUndefined()
    // Every write says it is JSON, even one with nothing to send.
    expect(headers(1)['Content-Type']).toBe('application/json')
    expect(headers(2)['Content-Type']).toBe('application/json')
    expect(calls[2].body).toBe('{}')
    const [{ id }] = (await api.listPages({ limit: 1 })).items
    await api.deletePage(id)
    expect((calls.at(-1)!.init?.headers as Record<string, string>)['Content-Type']).toBe('application/json')
  })

  it('asks for keepalive only when the body is small enough for the browser to allow', async () => {
    const [{ id }] = (await api.listPages({ limit: 1 })).items
    const p = await api.getPage(id)
    await api.savePage(id, { baseRev: p.rev, meta: p.meta, body: '小\n' }, { keepalive: true })
    expect(calls.at(-1)!.init?.keepalive).toBe(true)
    const big = await api.getPage(id)
    await api.savePage(id, { baseRev: big.rev, meta: big.meta, body: '字'.repeat(30_000) }, { keepalive: true })
    expect(calls.at(-1)!.init?.keepalive).toBeUndefined()
  })

  it('turns an unreachable server into a network error', async () => {
    globalThis.fetch = (() => Promise.reject(new TypeError('Failed to fetch'))) as typeof fetch
    await expect(api.meta()).rejects.toMatchObject({ code: 'network', status: 0 })
  })

  it('turns an HTML answer (proxy with no server) into a network error', async () => {
    globalThis.fetch = (() =>
      Promise.resolve(new Response('<html>bad gateway</html>', { status: 502 }))) as typeof fetch
    await expect(api.meta()).rejects.toMatchObject({ code: 'network' })
  })
})

describe('403 forbidden', () => {
  const refuse = () =>
    (globalThis.fetch = (() =>
      Promise.resolve(
        new Response(JSON.stringify({ error: 'forbidden', message: 'host not allowed' }), {
          status: 403,
          headers: { 'Content-Type': 'application/json' },
        }),
      )) as typeof fetch)

  it("is mapped to a clear Chinese message that names this page's origin", async () => {
    refuse()
    const err = await api.createPage({}).catch((e) => e)
    expect(err.code).toBe('forbidden')
    expect(err.status).toBe(403)
    expect(err.message).toBe(forbiddenMessage(location.origin))
    expect(err.message).toContain(location.origin)
    expect(err.message).toContain('--allow-origin')
    expect(err.message).not.toContain('host not allowed')
  })

  it('reaches every listener, from any request (a read or a save alike)', async () => {
    refuse()
    const seen: string[] = []
    const off = onForbidden((m) => seen.push(m))
    await api.tags().catch(() => undefined)
    await api.savePage('01JD3K8Q7Z', { baseRev: 'r', meta: {}, body: '' }).catch(() => undefined)
    off()
    await api.meta().catch(() => undefined)
    expect(seen).toHaveLength(2)
    expect(seen[0]).toContain(location.origin)
  })

  it("a member refused for want of a permission keeps the server's words and is no refused origin; the app is told the space's access changed", async () => {
    const message = 'your role in this space does not allow that; it needs the write permission'
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response(JSON.stringify({ error: 'no_permission', message }), { status: 403 }),
      )) as typeof fetch
    const origin: string[] = []
    let access = 0
    const offOrigin = onForbidden((m) => origin.push(m))
    const offAccess = onSpaceAccess(() => access++)
    const err = await api.createPage({}).catch((e) => e)
    offOrigin()
    offAccess()
    // By its code: the Chinese sentence, not the server's English one.
    expect(err).toMatchObject({
      status: 403,
      code: 'no_permission',
      message: '你在这个空间里的角色不允许这样做。',
      serverMessage: message,
    })
    expect(origin).toEqual([])
    expect(access).toBe(1)
  })

  it('is told apart by its code, not its words: a refusal with the permission wording but the code forbidden is still the origin notice', async () => {
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response(JSON.stringify({ error: 'forbidden', message: 'your role in this space does not allow that' }), {
          status: 403,
        }),
      )) as typeof fetch
    const origin: string[] = []
    let access = 0
    const offOrigin = onForbidden((m) => origin.push(m))
    const offAccess = onSpaceAccess(() => access++)
    const err = await spaceApi('01SPACE0001')
      .members()
      .catch((e) => e)
    offOrigin()
    offAccess()
    expect(err).toMatchObject({ status: 403, code: 'forbidden', message: forbiddenMessage(location.origin) })
    expect(origin).toHaveLength(1)
    expect(access).toBe(0)
  })

  it('a disabled space says so (space_disabled) and tells the app too', async () => {
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response(
          JSON.stringify({ error: 'space_disabled', message: 'this space has been disabled by an administrator' }),
          { status: 403 },
        ),
      )) as typeof fetch
    let access = 0
    const off = onSpaceAccess(() => access++)
    const err = await api.tree().catch((e) => e)
    off()
    expect(err).toMatchObject({ status: 403, code: 'space_disabled' })
    expect(access).toBe(1)
  })

  it('the members and administration endpoints are called as docs/api.md names them', async () => {
    const owner = spaceApi('01SPACE0001')
    await owner.members().catch(() => undefined)
    await owner.addMember('tang', 'viewer').catch(() => undefined)
    await owner.setMemberRole('01USER00001', 'editor').catch(() => undefined)
    await owner.removeMember('01USER00001').catch(() => undefined)
    await adminApi.adminSpaces({ q: '团队 a', cursor: 'c1', limit: 20 }).catch(() => undefined)
    await adminApi.adminSpaces().catch(() => undefined)
    await adminApi.adminResizeSpace('01SPACE0001').catch(() => undefined)
    await adminApi.adminTransferSpace('01SPACE0001', '01USER00001').catch(() => undefined)
    await adminApi.adminDisableSpace('01SPACE0001').catch(() => undefined)
    await adminApi.adminEnableSpace('01SPACE0001').catch(() => undefined)
    await adminApi.adminDeleteSpace('01SPACE0001').catch(() => undefined)
    await adminApi.adminStatus().catch(() => undefined)
    expect(calls.map((c) => `${c.method} ${c.url}${c.body ? ' ' + c.body : ''}`)).toEqual([
      'GET /api/spaces/01SPACE0001/members',
      'POST /api/spaces/01SPACE0001/members {"username":"tang","role":"viewer"}',
      'PATCH /api/spaces/01SPACE0001/members/01USER00001 {"role":"editor"}',
      'DELETE /api/spaces/01SPACE0001/members/01USER00001 {}',
      `GET /api/admin/spaces?q=${encodeURIComponent('团队 a').replace(/%20/g, '+')}&cursor=c1&limit=20`,
      'GET /api/admin/spaces',
      'POST /api/admin/spaces/01SPACE0001/size {}',
      'POST /api/admin/spaces/01SPACE0001/transfer {"userId":"01USER00001"}',
      'POST /api/admin/spaces/01SPACE0001/disable {}',
      'POST /api/admin/spaces/01SPACE0001/enable {}',
      'DELETE /api/admin/spaces/01SPACE0001 {}',
      'GET /api/admin/status',
    ])
  })

  const answer = (status: number, body: unknown, headers?: Record<string, string>) =>
    (() => Promise.resolve(new Response(JSON.stringify(body), { status, headers }))) as typeof fetch

  it('an invalid request says what the code says, and the server sentence after it', async () => {
    globalThis.fetch = answer(400, { error: 'invalid', message: '不对' })
    const err = await api.createPage({}).catch((e) => e)
    expect(err.message).toBe('请求的内容不对，请检查后再试。（不对）')
    expect(err.serverMessage).toBe('不对')
  })

  it('shows the text of the code, not the server English, and fills in what the answer says it is about', async () => {
    globalThis.fetch = answer(401, { error: 'unauthenticated', message: 'wrong username or password' })
    expect((await accountApi.login({ identifier: 'a', password: 'b' }).catch((e) => e)).message).toBe(
      '用户名或密码不对，或者登录已失效。',
    )
    globalThis.fetch = answer(413, {
      error: 'file_too_large',
      message: 'x',
      name: 'a.png',
      size: 12582912,
      limit: 10485760,
    })
    expect((await api.createPage({}).catch((e) => e)).message).toBe('“a.png”（12 MB）超过了单个文件的上限 10 MB。')
    globalThis.fetch = answer(403, { error: 'quota_exceeded', message: 'x', quota: 'spaces', limit: 3, used: 3 })
    expect((await api.createPage({}).catch((e) => e)).message).toBe('空间数量已达上限（最多 3 个，已有 3 个）。（x）')
    globalThis.fetch = answer(503, { error: 'not_cached', message: 'x' }, { 'Retry-After': '5' })
    expect((await api.createPage({}).catch((e) => e)).message).toBe('这个空间的内容还不在服务器上，请 5 秒后再试。')
  })

  it('shows the server message only for a code it has no text for', async () => {
    globalThis.fetch = answer(400, { error: 'brand_new_code', message: 'Something new.' })
    expect((await api.createPage({}).catch((e) => e)).message).toBe('Something new.')
    globalThis.fetch = answer(400, {})
    expect((await api.createPage({}).catch((e) => e)).message).toBe('请求失败（400）')
  })
})

describe('spaces in URLs', () => {
  it('every space call carries its own space id, encoded', async () => {
    const a = spaceApi('01JD3K8Q7Z')
    await a.tags().catch(() => undefined)
    await a.putDraft('01AAAAAAAA', { baseRev: 'r', meta: {}, body: '', prev: '' }).catch(() => undefined)
    await a.commitPage('01AAAAAAAA', 'v1').catch(() => undefined)
    await a.deleteDraft('01AAAAAAAA').catch(() => undefined)
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual([
      'GET /api/spaces/01JD3K8Q7Z/tags',
      'PUT /api/spaces/01JD3K8Q7Z/pages/01AAAAAAAA/draft',
      'POST /api/spaces/01JD3K8Q7Z/pages/01AAAAAAAA/commit',
      'DELETE /api/spaces/01JD3K8Q7Z/pages/01AAAAAAAA/draft',
    ])
    await spaceApi('a/b c')
      .tags()
      .catch(() => undefined)
    expect(calls.at(-1)!.url).toBe('/api/spaces/a%2Fb%20c/tags')
  })

  it('a commit and a draft delete carry the JSON content type even with nothing to say', async () => {
    const [{ id }] = (await api.listPages({ limit: 1 })).items
    await spaceApi('default')
      .commitPage(id, 'nope')
      .catch(() => undefined)
    await spaceApi('default').deleteDraft(id)
    for (const c of calls.slice(-2))
      expect((c.init?.headers as Record<string, string>)['Content-Type']).toBe('application/json')
  })

  it('a draft store uses keepalive when small, like a save', async () => {
    const [{ id }] = (await api.listPages({ limit: 1 })).items
    const p = await api.getPage(id)
    await api.putDraft(id, { baseRev: p.rev, meta: p.meta, body: '小\n', prev: '' }, { keepalive: true })
    expect(calls.at(-1)!.init?.keepalive).toBe(true)
    expect((await api.getPage(id)).draft?.body).toBe('小\n')
  })

  it('a commit sends its version in the body, a delete with a version puts it in the query, and a 409 carries the draft and the page', async () => {
    const [{ id }] = (await api.listPages({ limit: 1 })).items
    const p = await api.getPage(id)
    const r = await api.putDraft(id, { baseRev: p.rev, meta: p.meta, body: '甲\n', prev: '' })
    expect(JSON.parse(calls.at(-1)!.body!).prev).toBe('')
    const e = await api.commitPage(id, 'wrong').catch((x) => x)
    expect(JSON.parse(calls.at(-1)!.body!)).toEqual({ version: 'wrong' })
    expect(e).toMatchObject({ status: 409, code: 'conflict' })
    expect(e.draft.version).toBe(r.version)
    expect(e.current.id).toBe(id)
    await api.deleteDraft(id, r.version)
    expect(calls.at(-1)!.url).toBe(`/api/spaces/default/pages/${id}/draft?version=${encodeURIComponent(r.version)}`)
    const gone = await api.commitPage(id, r.version).catch((x) => x)
    expect(gone.draft).toBeNull()
  })

  it('sends the session cookie as same-origin credentials', async () => {
    await api.tags()
    expect(calls[0].init?.credentials).toBe('same-origin')
  })
})

describe('being signed out', () => {
  // Nobody is signed in: what a space or an account answers is a 401 (the server's own, here declared).
  const unauthenticated = (server: FixtureServer) => {
    server.fail('GET', '/api/spaces/*', 401, { code: 'unauthenticated' })
    server.fail('GET', '/api/account', 401, { code: 'unauthenticated' })
  }
  beforeEach(() => {
    fx = createFixtureServer({ mode: 'accounts', empty: true })
    unauthenticated(fx)
    globalThis.fetch = noting(fx)
    markSignedIn()
  })
  afterEach(() => markSignedIn())

  it('the first 401 tells the app once; several failing requests do not make a storm', async () => {
    let told = 0
    const off = onSignedOut(() => told++)
    const results = await Promise.allSettled([
      api.tags(),
      api.tree(),
      api.listPages(),
      api.getPage('01AAAAAAAA'),
      accountApi.account(),
    ])
    off()
    expect(
      results.every((r) => r.status === 'rejected' && r.reason instanceof ApiError && r.reason.status === 401),
    ).toBe(true)
    expect(told).toBe(1)
    expect(isSignedOut()).toBe(true)
  })

  it('tells the app why, when the 401 says so; a 401 with no reason, or one it does not know, gives none', async () => {
    for (const reason of [
      'expired',
      'signed_out_elsewhere',
      'password_changed',
      'disabled',
      'something_new',
      undefined,
    ]) {
      markSignedIn()
      globalThis.fetch = noting(fx)
      await accountApi.login({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password })
      // The server answers the cookie of a session that ended with its reason.
      globalThis.fetch = async () =>
        new Response(JSON.stringify({ error: 'unauthenticated', message: 'sign in', ...(reason ? { reason } : {}) }), {
          status: 401,
          headers: { 'Content-Type': 'application/json' },
        })
      const told: (string | undefined)[] = []
      const off = onSignedOut((r) => told.push(r))
      await api.tags().catch(() => undefined)
      off()
      // No reason is a cookie the server knows nothing of (a deleted person, an old record): not an expired one.
      expect(told).toEqual([reason && ENDED_REASONS.includes(reason as never) ? reason : undefined])
    }
  })

  it('until someone signs in, requests that need a session fail on the spot, without reaching the server', async () => {
    await api.tags().catch(() => undefined)
    const before = calls.length
    const e = await api.savePage('01AAAAAAAA', { baseRev: 'r', meta: {}, body: '' }).catch((x) => x)
    expect(e).toMatchObject({ status: 401, code: 'unauthenticated' })
    expect(calls.length).toBe(before)
    // The sign-in calls still go out.
    await accountApi.session()
    await accountApi.login({ identifier: 'nobody', password: 'x' }).catch(() => undefined)
    expect(calls.length).toBe(before + 2)
  })

  it('a wrong password is an answer to the login, not a lost session', async () => {
    let told = 0
    const off = onSignedOut(() => told++)
    const e = await accountApi.login({ identifier: 'nobody', password: 'wrong-one' }).catch((x) => x)
    off()
    expect(e).toMatchObject({ status: 401, code: 'unauthenticated' })
    expect(told).toBe(0)
    expect(isSignedOut()).toBe(false)
  })

  it('a passkey refused at verifying for an organisation is an answer to that step, not a lost session', async () => {
    let told = 0
    const off = onSignedOut(() => told++)
    globalThis.fetch = async () =>
      new Response(JSON.stringify({ error: 'passkey_failed', message: 'The passkey was not accepted.' }), {
        status: 401,
        headers: { 'Content-Type': 'application/json' },
      })
    const begin = await accountApi.verifyPasskeyBegin('T000000001').catch((x) => x)
    const finish = await accountApi.verifyPasskeyFinish('c1', {}).catch((x) => x)
    off()
    expect(begin).toMatchObject({ status: 401, code: 'passkey_failed' })
    expect(finish).toMatchObject({ status: 401, code: 'passkey_failed' })
    expect(told).toBe(0)
    expect(isSignedOut()).toBe(false)
  })

  it('signing in re-opens the door, and a session that shows a user does too', async () => {
    await api.tags().catch(() => undefined)
    expect(isSignedOut()).toBe(true)
    // Signing in: the server answers a session now.
    fx.clear()
    await accountApi.login({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password })
    expect(isSignedOut()).toBe(false)
    const spaceId = (await accountApi.spaces()).spaces[0].id
    expect(await spaceApi(spaceId).tags()).toEqual({ tags: [] })
    await accountApi.logout()
    unauthenticated(fx)
    await spaceApi(spaceId)
      .tags()
      .catch(() => undefined)
    expect(isSignedOut()).toBe(true)
    markSignedIn()
    fx.clear()
    await accountApi.login({ identifier: MOCK_ADMIN.username, password: MOCK_ADMIN.password })
    await spaceApi(spaceId)
      .tags()
      .catch(() => undefined)
    expect((await accountApi.session()).user?.username).toBe(MOCK_ADMIN.username)
    expect(isSignedOut()).toBe(false)
  })
})

describe('429 and 403 that are not about the origin', () => {
  it('a 429 carries how long to wait, from Retry-After', async () => {
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response(JSON.stringify({ error: 'rate_limited', message: '慢一点' }), {
          status: 429,
          headers: { 'Retry-After': '42' },
        }),
      )) as typeof fetch
    const e = await accountApi.login({ identifier: 'a', password: 'b' }).catch((x) => x)
    expect(e).toMatchObject({
      status: 429,
      code: 'rate_limited',
      retryAfter: 42,
      message: '尝试次数太多，请 42 秒后再试。',
      serverMessage: '慢一点',
    })
  })

  it('a 403 on account, user, invite and setup requests keeps the server message and does not raise the origin notice', async () => {
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response(JSON.stringify({ error: 'forbidden', message: '当前密码不对' }), { status: 403 }),
      )) as typeof fetch
    const seen: string[] = []
    const off = onForbidden((m) => seen.push(m))
    const results = await Promise.all([
      accountApi.changePassword({ current: 'x', new: 'a-long-password' }).catch((x) => x),
      adminApi.users().catch((x) => x),
      adminApi.createInvite().catch((x) => x),
      accountApi.setup({ token: 't', username: 'ab', password: 'a-long-password' }).catch((x) => x),
      // The space limit: the server's message goes to the new-space dialog.
      accountApi.createSpace('第十一个').catch((x) => x),
    ])
    off()
    // A forbidden stands for many refusals, so the server's sentence follows the text of the code.
    for (const e of results)
      expect(e).toMatchObject({ status: 403, code: 'forbidden', message: '没有权限这样做。（当前密码不对）' })
    expect(seen).toEqual([])
  })

  it('a 403 on a page request is still the origin notice', async () => {
    globalThis.fetch = (() =>
      Promise.resolve(
        new Response(JSON.stringify({ error: 'forbidden', message: 'x' }), { status: 403 }),
      )) as typeof fetch
    const seen: string[] = []
    const off = onForbidden((m) => seen.push(m))
    await spaceApi('default')
      .tags()
      .catch(() => undefined)
    off()
    expect(seen).toHaveLength(1)
  })
})

describe('a remote that cannot be reached', () => {
  const answer = (status: number, body: unknown) =>
    (() =>
      Promise.resolve(
        new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } }),
      )) as typeof fetch

  it("503 unavailable is its own error code with the server's message, and tells the listeners once", async () => {
    const { onUnavailable, isUnavailable } = await import('./client')
    globalThis.fetch = answer(503, { error: 'unavailable', message: '远端仓库现在连不上' })
    let told = 0
    const off = onUnavailable(() => told++)
    const e = await api.commitPage('01ZZZZZZZZ', 'v1').catch((x: unknown) => x)
    off()
    expect(e).toBeInstanceOf(ApiError)
    expect(isUnavailable(e)).toBe(true)
    expect(e).toMatchObject({
      status: 503,
      code: 'unavailable',
      message: '暂时连不上，你的内容没有丢，请稍后再试。（远端仓库现在连不上）',
      serverMessage: '远端仓库现在连不上',
    })
    expect(told).toBe(1)
  })

  it('a 403 from the remote endpoints is about the host, not a refused origin', async () => {
    const seen: string[] = []
    const off = onForbidden((m) => seen.push(m))
    globalThis.fetch = answer(403, { error: 'forbidden', message: '管理员没有允许连接 example.org' })
    const e = await api
      .connectRemote({ url: 'https://example.org/a.git', credential: { type: 'ssh' } })
      .catch((x: unknown) => x)
    off()
    expect(e).toMatchObject({
      status: 403,
      code: 'forbidden',
      message: '没有权限这样做。（管理员没有允许连接 example.org）',
    })
    expect(seen).toEqual([])
  })

  it('history and version paths and the remote endpoints go where the contract says', async () => {
    const [{ id }] = (await api.listPages({ limit: 1 })).items
    fx.reply('GET', '/api/spaces/default/pages/:id/history', { items: [], next: '' })
    await api.history(id, { limit: 5 })
    await expect(api.version(id, 'abc')).rejects.toMatchObject({ status: 404 })
    await expect(api.getRemote()).rejects.toMatchObject({ status: 404 })
    expect(calls.slice(-3).map((c) => `${c.method} ${c.url}`)).toEqual([
      `GET /api/spaces/default/pages/${id}/history?limit=5`,
      `GET /api/spaces/default/pages/${id}/versions/abc`,
      'GET /api/spaces/default/remote',
    ])
  })
})
