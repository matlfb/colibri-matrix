// colibri-matrix sidecar: the Colibri half of the bridge.
//
// The Go bridge starts this process and talks to it in JSON lines over stdin/stdout:
//   bridge → sidecar  {"id": 1, "method": "spaces", "params": {...}}
//   sidecar → bridge  {"id": 1, "result": ...}  or  {"id": 1, "error": {"code": "...", "message": "..."}}
//   sidecar → bridge  {"event": "message", "login": "<did>", "data": {...}}
// Logs go to stderr as JSON lines, which the bridge copies into its own log.
//
// It holds the atproto OAuth sessions (confidential client: private_key_jwt + DPoP) and one
// ColibriClient (the official Colibri SDK) per signed-in account.
import { createInterface } from 'node:readline'
import { createServer } from 'node:http'
import { mkdirSync, readFileSync, writeFileSync, renameSync, existsSync, rmSync, statSync, rmdirSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { randomUUID } from 'node:crypto'
import { Agent } from '@atproto/api'
import { JoseKey } from '@atproto/jwk-jose'
import { NodeOAuthClient } from '@atproto/oauth-client-node'
import { ColibriClient } from '@colibri-social/sdk'
import { FileStore } from '@colibri-social/sdk/file-store'
import { parseMarkdown, facetsToSource } from '@colibri-social/bridge-core'

const env = (k, d) => process.env[k] ?? d
const DATA = env('COLIBRI_DATA_DIR', './data')
const APPVIEW = env('COLIBRI_APPVIEW', 'https://api.colibri.social')
const APPVIEW_DID = env('COLIBRI_APPVIEW_DID', 'did:web:api.colibri.social')
// Where the OAuth client metadata is published, e.g. https://example.com/colibri-matrix.
// Unset: a loopback (development) client, whose sessions end after two weeks.
const PUBLIC_URL = env('COLIBRI_OAUTH_PUBLIC_URL', '').replace(/\/+$/, '')
const LISTEN = env('COLIBRI_OAUTH_LISTEN', '') // host:port for metadata + callback, e.g. 127.0.0.1:29350
const CLIENT_NAME = env('COLIBRI_OAUTH_CLIENT_NAME', 'Colibri ↔ Matrix bridge')

mkdirSync(DATA, { recursive: true, mode: 0o700 })
mkdirSync(join(DATA, 'clients'), { recursive: true, mode: 0o700 })
mkdirSync(join(DATA, 'tmp'), { recursive: true, mode: 0o700 })

// ---------- logging and protocol ----------

const log = (level, msg, extra = {}) => process.stderr.write(JSON.stringify({ level, msg, ...extra }) + '\n')
const send = (obj) => process.stdout.write(JSON.stringify(obj) + '\n')
const emit = (event, login, data) => send({ event, login, data })

class RPCError extends Error {
  constructor(code, message) { super(message); this.code = code }
}

// ---------- OAuth ----------

const AUD = `${APPVIEW_DID}#colibri_appview`
// What the bridge may do: read and post in the user's Colibri communities, plus the few
// account calls it needs (list communities, write mode, blobs). Not the whole Colibri account.
const ACCOUNT_RPCS = [
  'actor.listCommunities', 'actor.getProfile', 'server.describeServer', 'server.listNodes',
  'server.getRateLimits', 'blob.get', 'polyfill.getStatus', 'polyfill.applyWrites',
  'polyfill.getRecord', 'polyfill.listRecords', 'polyfill.uploadBlob', 'polyfill.getBlob',
].map((m) => `social.colibri.beta.${m}`)
export const SCOPE = [
  'atproto',
  'blob:*/*',
  'rpc:social.colibri.beta.sync.subscribeEvents?aud=*',
  `include:social.colibri.beta.permissionMessaging?aud=${AUD}`,
  `rpc?${ACCOUNT_RPCS.map((m) => `lxm=${m}`).join('&')}&aud=${AUD}`,
].join(' ')

const file = (name) => join(DATA, name)

function jsonStore(name) {
  const read = () => { try { return JSON.parse(readFileSync(file(name), 'utf8')) } catch { return {} } }
  const write = (o) => {
    const tmp = file(`${name}.${process.pid}.tmp`)
    writeFileSync(tmp, JSON.stringify(o), { mode: 0o600 })
    renameSync(tmp, file(name))
  }
  return {
    async get(k) { return read()[k] },
    async set(k, v) { const o = read(); o[k] = v; write(o) },
    async del(k) { const o = read(); delete o[k]; write(o) },
  }
}

// Serialises token refreshes: a refresh token is single use.
const locks = new Map()
async function requestLock(name, fn) {
  while (locks.has(name)) await locks.get(name).catch(() => {})
  const p = (async () => fn())()
  locks.set(name, p)
  try { return await p } finally { locks.delete(name) }
}

async function signingKey() {
  const path = file('oauth-key.json')
  if (!existsSync(path)) {
    const key = await JoseKey.generate(['ES256'], 'colibri-matrix-1')
    writeFileSync(path, JSON.stringify(key.privateJwk), { mode: 0o600 })
    log('info', 'Generated the OAuth signing key')
  }
  return JoseKey.fromImportable(readFileSync(path, 'utf8'), 'colibri-matrix-1')
}

function metadata() {
  if (!PUBLIC_URL) {
    // Loopback client: nothing to publish, the redirected URL is pasted back to the bot.
    const q = new URLSearchParams({ redirect_uri: 'http://127.0.0.1/callback', scope: SCOPE })
    return {
      client_id: `http://localhost?${q}`,
      redirect_uris: ['http://127.0.0.1/callback'],
      scope: SCOPE,
      grant_types: ['authorization_code', 'refresh_token'],
      response_types: ['code'],
      application_type: 'native',
      token_endpoint_auth_method: 'none',
      dpop_bound_access_tokens: true,
    }
  }
  return {
    client_id: `${PUBLIC_URL}/client-metadata.json`,
    client_name: CLIENT_NAME,
    client_uri: PUBLIC_URL,
    redirect_uris: [`${PUBLIC_URL}/callback`],
    grant_types: ['authorization_code', 'refresh_token'],
    response_types: ['code'],
    scope: SCOPE,
    application_type: 'web',
    token_endpoint_auth_method: 'private_key_jwt',
    token_endpoint_auth_signing_alg: 'ES256',
    dpop_bound_access_tokens: true,
    jwks_uri: `${PUBLIC_URL}/jwks.json`,
  }
}

let oauthPromise
function oauth() {
  oauthPromise ??= (async () => new NodeOAuthClient({
    clientMetadata: metadata(),
    keyset: PUBLIC_URL ? [await signingKey()] : undefined,
    stateStore: jsonStore('oauth-states.json'),
    sessionStore: jsonStore('oauth-sessions.json'),
    requestLock,
  }))()
  return oauthPromise
}

// Pending sign-ins, by OAuth state: the bridge waits on them.
const pending = new Map()

async function finishCallback(params) {
  const c = await oauth()
  const { session, state } = await c.callback(params)
  const agent = new Agent(session)
  let handle = session.did
  try { handle = (await agent.com.atproto.repo.describeRepo({ repo: session.did })).data.handle } catch {}
  const result = { did: session.did, handle }
  if (state && pending.has(state)) { pending.get(state).resolve(result); pending.delete(state) }
  return { ...result, state }
}

// Serves the client metadata, the JWKS and the OAuth callback when COLIBRI_OAUTH_LISTEN is set.
// Put it behind the HTTPS address in COLIBRI_OAUTH_PUBLIC_URL.
function startHTTP() {
  if (!LISTEN) return
  const [host, port] = LISTEN.includes(':') ? [LISTEN.slice(0, LISTEN.lastIndexOf(':')), LISTEN.slice(LISTEN.lastIndexOf(':') + 1)] : ['127.0.0.1', LISTEN]
  const page = (title, body) => `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width"><title>${title}</title><body style="font:16px system-ui;max-width:32em;margin:3em auto;padding:0 1em"><h1>${title}</h1><p>${body}</p>`
  createServer(async (req, res) => {
    const url = new URL(req.url, 'http://x')
    const path = url.pathname.replace(/\/+$/, '').split('/').pop()
    try {
      if (path === 'client-metadata.json') {
        res.writeHead(200, { 'content-type': 'application/json', 'access-control-allow-origin': '*', 'cache-control': 'max-age=300' })
        return res.end(JSON.stringify(metadata()))
      }
      if (path === 'jwks.json') {
        res.writeHead(200, { 'content-type': 'application/json', 'access-control-allow-origin': '*', 'cache-control': 'max-age=300' })
        return res.end(JSON.stringify((await oauth()).jwks))
      }
      if (path === 'callback') {
        try {
          const r = await finishCallback(url.searchParams)
          emit('oauth.done', r.did, r)
          res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' })
          return res.end(page('Connected ✅', `Signed in as <b>${escapeHTML(r.handle)}</b>. You can close this page and go back to your chat app.`))
        } catch (e) {
          const state = url.searchParams.get('state')
          if (state && pending.has(state)) { pending.get(state).reject(e); pending.delete(state) }
          log('warn', 'OAuth callback failed', { error: String(e?.message ?? e) })
          res.writeHead(400, { 'content-type': 'text/html; charset=utf-8' })
          return res.end(page('Sign-in failed', escapeHTML(String(e?.message ?? e)) + '<br>Start again from your chat app.'))
        }
      }
      res.writeHead(404); res.end()
    } catch (e) {
      res.writeHead(500); res.end()
    }
  }).listen(Number(port), host, () => log('info', `OAuth endpoints on http://${host}:${port}`))
}

const escapeHTML = (s) => String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c])

// ---------- Colibri clients ----------

const clients = new Map() // did → ColibriClient

// Echo suppression: messages this bridge sent come back on the live socket. The bridge already
// has them, so they're dropped. A send in flight holds the account's own new messages until it
// knows the record key it got.
const sentKeys = new Map() // `${did}|${channel}|${rkey}` → time
const inFlight = new Map() // `${did}|${channel}` → count
const keyOf = (did, channel, rkey) => `${did}|${channel}|${rkey}`
const editedKeys = new Map() // same keys → time of an edit made from Matrix
async function isEcho(did, m) {
  if (m.author?.did !== did) return false
  const flight = `${did}|${m.channel.ref}`
  for (let i = 0; i < 50 && (inFlight.get(flight) ?? 0) > 0 && !sentKeys.has(keyOf(did, m.channel.ref, m.rkey)); i++) {
    await new Promise((r) => setTimeout(r, 200))
  }
  return sentKeys.has(keyOf(did, m.channel.ref, m.rkey))
}
setInterval(() => { for (const [k, t] of sentKeys) if (Date.now() - t > 600_000) sentKeys.delete(k) }, 60_000).unref()

async function restoreAgent(did) {
  const c = await oauth()
  try {
    return new Agent(await c.restore(did))
  } catch (e) {
    throw new RPCError('session_invalid', `The Colibri sign-in ended (${e?.message ?? e}). Sign in again.`)
  }
}

function clientFor(did) {
  const c = clients.get(did)
  if (!c) throw new RPCError('not_connected', `${did} is not connected`)
  return c
}

async function connect(did) {
  if (clients.has(did)) return { did }
  const agent = await restoreAgent(did)
  const store = new FileStore(join(DATA, 'clients', `${did.replace(/[^a-zA-Z0-9]/g, '_')}.json`))
  const client = new ColibriClient({ agent, appView: APPVIEW, store, watch: 'all', ignoreSelf: false, catchUp: true })
  clients.set(did, client)
  const on = (name, fn) => client.on(name, async (v) => {
    try { await fn(v) } catch (e) { log('warn', `Failed to forward ${name}`, { did, error: String(e?.stack ?? e) }) }
  })
  on('message', async (m) => { if (!(await isEcho(did, m))) emit('message', did, await messageOutFull(did, m)) })
  on('messageUpdate', async (m) => { const k = keyOf(did, m.channel.ref, m.rkey); if (Date.now() - (editedKeys.get(k) ?? 0) > 30_000) emit('messageUpdate', did, await messageOutFull(did, m)) })
  on('messageDelete', ({ channel, rkey }) => emit('messageDelete', did, { channel: channel.ref, space: channel.space.did, rkey }))
  on('reactionAdd', async (r) => emit('reactionAdd', did, await reactionOutFull(did, r)))
  on('reactionRemove', async (r) => emit('reactionRemove', did, await reactionOutFull(did, r)))
  on('channelCreate', (ch) => emit('channelCreate', did, channelOut(ch.view, ch.space.did)))
  on('channelUpdate', (ch) => emit('channelUpdate', did, channelOut(ch.view, ch.space.did)))
  on('channelDelete', (ch) => emit('channelDelete', did, channelOut(ch.view, ch.space.did)))
  on('memberLeave', ({ space, did: who }) => {
    if (who === did) emit('spaceLeave', did, { space: space.did })
    else emit('memberLeave', did, { space: space.did, did: who })
  })
  on('memberJoin', (m) => emit('memberJoin', did, { space: m.space.did, profile: memberOut(m) }))
  on('memberUpdate', (m) => emit('memberUpdate', did, { space: m.space.did, profile: memberOut(m) }))
  client.on('error', (e) => log('warn', 'Colibri client error', { did, error: String(e?.stack ?? e) }))
  client.live.on('status', (status) => emit('status', did, { status: String(status) }))
  try {
    await client.connect(30_000)
  } catch (e) {
    client.close(); clients.delete(did)
    if (String(e?.message ?? e).match(/auth|token|session|401/i)) throw new RPCError('session_invalid', String(e?.message ?? e))
    throw e
  }
  return { did }
}

// ---------- conversions ----------

// A Space member as a profile: their nickname in that Space wins over their display name.
const memberOut = (m) => ({ ...profileOut(m.actor ?? m.view?.actor ?? {}), did: m.did, ...(m.nickname ? { displayName: m.nickname } : {}) })
const profileOut = (p) => p && ({ did: p.did, handle: p.handle, displayName: p.displayName, avatar: p.avatar, isBot: !!p.isBot, bridge: p.bridge ?? null })

// Mentions become links to a colibri-mention: address the Go side turns into a Matrix pill.
// People bridged in from another service post through the community's DID, hence space=platform=id.
const MENTION_SCHEME = 'colibri-mention:'
// Custom emoji become colibri-emoji:<at-uri> links; the Go side puts the image in their place.
const EMOJI_SCHEME = 'colibri-emoji:'

// Custom emoji by URI: { name, image, mimeType }, looked up once per URI. They are public
// blue.moji.collection.item records: read from their owner's PDS, no sign-in needed (the AppView's
// getEmojis wants an OAuth scope the session may not have).
const emojiCache = new Map()
const emojiMiss = new Map() // uri -> when it last failed (tried again after 10 minutes)
const pdsCache = new Map()
const EMOJI_FORMATS = ['png_128', 'webp_128', 'gif_128', 'apng_128', 'original']

async function pdsOf(did) {
  if (pdsCache.has(did)) return pdsCache.get(did)
  const url = did.startsWith('did:web:')
    ? `https://${decodeURIComponent(did.slice(8))}/.well-known/did.json`
    : `https://plc.directory/${did}`
  const res = await fetch(url, { signal: AbortSignal.timeout(10_000) })
  if (!res.ok) throw new Error(`DID document ${res.status}`)
  const doc = await res.json()
  const pds = (doc.service ?? []).find((x) => String(x.id).endsWith('#atproto_pds'))?.serviceEndpoint
  if (!pds) throw new Error('no PDS in DID document')
  pdsCache.set(did, pds.replace(/\/$/, ''))
  return pdsCache.get(did)
}

async function emojiRecord(uri) {
  const m = uri.match(/^at:\/\/([^/]+)\/([^/]+)\/([^/]+)$/)
  if (!m) throw new Error('not an at-uri')
  const [, repo, collection, rkey] = m
  const pds = await pdsOf(repo)
  const q = new URLSearchParams({ repo, collection, rkey })
  const res = await fetch(`${pds}/xrpc/com.atproto.repo.getRecord?${q}`, { signal: AbortSignal.timeout(10_000) })
  if (!res.ok) throw new Error(`getRecord ${res.status}`)
  const rec = await res.json()
  const v = rec.value ?? {}
  const formats = v.formats ?? {}
  const key = EMOJI_FORMATS.find((k) => formats[k]?.ref?.$link) ??
    Object.keys(formats).find((k) => formats[k]?.ref?.$link && !String(formats[k].mimeType).includes('lottie'))
  if (!key) throw new Error('no image format')
  const blob = formats[key]
  const b = new URLSearchParams({ did: repo, cid: blob.ref.$link })
  return { name: v.name ?? rkey, image: `${pds}/xrpc/com.atproto.sync.getBlob?${b}`, mimeType: blob.mimeType ?? '', cid: rec.cid ?? null }
}

async function resolveEmojis(_did, uris) {
  const now = Date.now()
  const want = [...new Set(uris.filter((u) => u && !emojiCache.has(u) && !(now - (emojiMiss.get(u) ?? 0) < 600_000)))]
  await Promise.all(want.map(async (u) => {
    try {
      emojiCache.set(u, await emojiRecord(u))
    } catch (e) {
      emojiMiss.set(u, now)
      log('warn', 'Failed to look up custom emoji', { uri: u, error: String(e?.message ?? e) })
    }
  }))
  return Object.fromEntries(uris.filter((u) => emojiCache.has(u)).map((u) => [u, emojiCache.get(u)]))
}

// A reaction's emoji for Colibri: a custom emoji's at-uri becomes its ":name:" and a ref to it.
async function reactionEmojiArgs(did, emoji) {
  if (!String(emoji).startsWith('at://')) return { emoji }
  const info = (await resolveEmojis(did, [emoji]))[emoji]
  if (!info) throw new RPCError('emoji_unknown', 'This custom emoji could not be found')
  const name = String(info.name).replace(/^:+|:+$/g, '')
  return { emoji: `:${name}:`, customEmoji: { uri: emoji, ...(info.cid ? { cid: info.cid } : {}) } }
}

const emojiURIs = (facets) => (facets ?? []).flatMap((f) => (f.features ?? [])
  .filter((ft) => String(ft?.$type ?? '').endsWith('#customEmoji') && ft.uri).map((ft) => ft.uri))

// messageOut with the custom emoji it uses, text and reactions, resolved.
async function messageOutFull(did, m) {
  const out = messageOut(m)
  const uris = [...emojiURIs(m.facets), ...emojiURIs(m.view?.forward?.facets), ...out.reactions.map((r) => r.customEmoji).filter(Boolean)]
  if (uris.length) out.emojis = await resolveEmojis(did, uris)
  return out
}

async function reactionOutFull(did, r) {
  const out = reactionOut(r)
  if (out.customEmoji) out.emojis = await resolveEmojis(did, [out.customEmoji])
  return out
}
function mentionLinks(facets, space) {
  return facets.map((f) => ({
    ...f,
    features: (f.features ?? []).map((ft) => {
      const kind = String(ft?.$type ?? '').split('#').pop()
      if (kind === 'mention' && ft.did) return { $type: 'social.colibri.beta.richtext.facet#link', uri: MENTION_SCHEME + ft.did }
      if (kind === 'customEmoji' && ft.uri) return { $type: 'social.colibri.beta.richtext.facet#link', uri: EMOJI_SCHEME + ft.uri }
      if (kind === 'bridgedMention' && ft.remoteId && space) {
        return { $type: 'social.colibri.beta.richtext.facet#link', uri: `${MENTION_SCHEME}${space}=${encodeURIComponent(ft.platform ?? '')}=${encodeURIComponent(ft.remoteId)}` }
      }
      return ft
    }),
  }))
}

function toMarkdown(text, facets, space) {
  if (!facets?.length) return text ?? ''
  try { return facetsToSource(text ?? '', mentionLinks(facets, space)).source } catch {}
  try { return facetsToSource(text ?? '', facets).source } catch { return text ?? '' }
}

// Link previews, minus the ones the author or the moderators hid.
function embedsOut(m) {
  const v = m.view ?? {}
  const labels = m.labels ?? []
  if (labels.some((l) => l.val === 'embeds-suppressed' && !l.neg && !l.scope?.length)) return []
  const hidden = new Set([...(m.suppressedEmbeds ?? v.suppressedEmbeds ?? []),
    ...labels.filter((l) => l.val === 'embeds-suppressed' && !l.neg).flatMap((l) => l.scope ?? [])])
  return (m.embeds ?? v.embeds ?? []).filter((e) => e?.uri && !hidden.has(e.uri)).slice(0, 5).map((e) => ({
    uri: e.uri, title: e.title ?? '', description: e.description ?? '', siteName: e.siteName ?? e.provider?.name ?? '',
    image: e.image?.url ? { url: e.image.url, width: e.image.width, height: e.image.height } : null,
  }))
}

// The message being replied to: { rkey, author } from the parent view, whatever its form.
function parentOut(parent) {
  if (!parent) return null
  const uri = parent.uri ?? parent.message?.uri
  const m = typeof uri === 'string' ? uri.match(/^at:\/\/[^/]+\/(did:[^/]+)\/[^/]+\/([^/?#]+)/) : null
  const author = parent.author?.did ?? parent.message?.author?.did ?? m?.[1]
  const rkey = parent.rkey ?? parent.message?.rkey ?? m?.[2]
  return rkey && author ? { rkey, author } : null
}

function messageOut(m) {
  const v = m.view
  return {
    rkey: m.rkey,
    uri: m.uri,
    channel: m.channel.ref,
    space: m.channel.space.did,
    author: profileOut(m.author),
    markdown: toMarkdown(m.text, m.facets, m.channel.space.did),
    embeds: embedsOut(m),
    text: m.text,
    createdAt: m.createdAt,
    updatedAt: m.updatedAt ?? null,
    placement: m.placement,
    parent: parentOut(m.parent),
    forward: v.forward ? { markdown: toMarkdown(v.forward.text, v.forward.facets, m.channel.space.did), createdAt: v.forward.createdAt } : null,
    attachments: (m.attachments ?? []).map((a) => ({ url: a.url, name: a.name, mimeType: a.mimeType, size: a.size, width: a.width, height: a.height, spoiler: !!a.spoiler, alt: a.alt })),
    reactions: (m.reactions ?? []).map((r) => ({ emoji: r.emoji, customEmoji: r.customEmoji?.uri ?? null, reactors: r.reactors ?? [] })),
    hidden: (m.labels ?? []).some((l) => l.val === 'hidden' && !l.neg),
    caughtUp: !!m.caughtUp,
  }
}

const reactionOut = (r) => ({ channel: r.channel.ref, space: r.channel.space.did, rkey: r.message.rkey, author: r.message.authorDid, emoji: r.emoji, customEmoji: r.customEmoji?.uri ?? null, actor: r.actor })

const channelOut = (view, space) => view && ({
  ref: view.space, space, name: view.name, type: String(view.type ?? '').split('.').pop(), description: view.description ?? '',
  category: view.category ?? null, private: !!view.private,
})

// ---------- methods ----------

const methods = {
  async 'oauth.start'({ handle }) {
    if (!handle) throw new RPCError('bad_request', 'A handle is needed')
    const c = await oauth()
    const state = randomUUID()
    const url = await c.authorize(handle.trim().replace(/^@/, ''), { state, scope: SCOPE })
    let resolve, reject
    const done = new Promise((res, rej) => { resolve = res; reject = rej })
    done.catch(() => {})
    pending.set(state, { resolve, reject, done, at: Date.now() })
    return { url: String(url), state, mode: PUBLIC_URL && LISTEN ? 'callback' : 'paste' }
  },
  // Waits for the browser to reach the callback (callback mode).
  async 'oauth.wait'({ state, timeout = 600_000 }) {
    const p = pending.get(state)
    if (!p) throw new RPCError('not_found', 'This sign-in expired. Start again.')
    return Promise.race([p.done, new Promise((_, rej) => setTimeout(() => rej(new RPCError('timeout', 'Sign-in timed out.')), timeout))])
  },
  // Paste mode: the user pastes the address the browser ended on.
  async 'oauth.finish'({ url }) {
    let params
    try { params = new URL(String(url).trim()).searchParams } catch { throw new RPCError('bad_request', 'That is not the address the browser ended on.') }
    if (!params.get('code') && !params.get('error')) throw new RPCError('bad_request', 'That address has no sign-in code in it.')
    return finishCallback(params)
  },
  'oauth.cancel'({ state }) { pending.delete(state); return {} },

  connect: ({ did }) => connect(did),
  disconnect({ did }) { clients.get(did)?.close(); clients.delete(did); return {} },
  // Custom emoji by at-uri (public records), for the bridge's own repairs.
  async emojis({ did, uris = [] }) {
    return await resolveEmojis(did, uris)
  },
  async logout({ did }) {
    clients.get(did)?.close(); clients.delete(did)
    try { const s = await (await oauth()).restore(did, false); await s.signOut() } catch {}
    try { rmSync(join(DATA, 'clients', `${did.replace(/[^a-zA-Z0-9]/g, '_')}.json`), { force: true }) } catch {}
    return {}
  },

  async whoami({ did }) {
    const c = clientFor(did)
    const out = await c.transport.appViewQuery('social.colibri.beta.actor.getProfile', { params: { actor: did } }).catch(() => null)
    return profileOut(out?.profile ?? out) ?? { did }
  },

  async profile({ did, actor }) {
    const c = clientFor(did)
    const out = await c.transport.appViewQuery('social.colibri.beta.actor.getProfile', { params: { actor } })
    return profileOut(out?.profile ?? out)
  },

  async spaces({ did }) {
    const c = clientFor(did)
    const out = await c.transport.appViewQuery('social.colibri.beta.actor.listCommunities', {})
    return (out.communities ?? []).map((s) => ({ did: s.did, handle: s.handle, name: s.name, description: s.description ?? '', picture: s.picture ?? null }))
  },

  // Every member of a Space (pages of 100, up to 5,000).
  async members({ did, space }) {
    const sp = clientFor(did).space(space)
    const out = []
    let cursor
    do {
      const page = await sp.members({ cursor, limit: 100 })
      out.push(...page.members.map(memberOut))
      cursor = page.cursor
    } while (cursor && out.length < 5000)
    return out
  },

  async channels({ did, space }) {
    const c = clientFor(did)
    const [chans, cats] = await Promise.all([
      c.space(space).channels(),
      c.transport.appViewQuery('social.colibri.beta.community.listCategories', { params: { community: space } }).catch(() => null),
    ])
    const catName = new Map()
    const order = new Map()
    let i = 0
    for (const cat of cats?.categories ?? []) {
      if (cat.rkey ?? cat.uri ?? cat.id) catName.set(cat.rkey ?? cat.uri ?? cat.id, cat.name)
      for (const ch of cat.channels ?? []) order.set(ch.space ?? ch, i++)
    }
    return chans
      .map((v) => ({ ...channelOut(v, space), categoryName: v.category ? catName.get(v.category) ?? catName.get(String(v.category).split('/').pop()) ?? null : null }))
      .sort((a, b) => (order.get(a.ref) ?? 1e9) - (order.get(b.ref) ?? 1e9))
  },

  async history({ did, channel, cursor, limit = 50, reverse = false }) {
    const c = clientFor(did)
    const page = await c.channel(channel).messages({ cursor, limit, reverse })
    return { messages: await Promise.all(page.messages.map((m) => messageOutFull(did, m))), cursor: page.cursor ?? null }
  },

  async send({ did, channel, markdown = '', replyTo, files = [] }) {
    const c = clientFor(did)
    const parsed = markdown ? parseMarkdown(markdown) : { text: '', facets: [] }
    const input = { text: parsed.text, facets: parsed.facets, files: files.map(readFile) }
    const ch = c.channel(channel)
    const flight = `${did}|${channel}`
    inFlight.set(flight, (inFlight.get(flight) ?? 0) + 1)
    try {
      const ref = replyTo ? await ch.message(replyTo.rkey, replyTo.author).reply(input) : await ch.send(input)
      sentKeys.set(keyOf(did, channel, ref.rkey), Date.now())
      return { rkey: ref.rkey, author: ref.authorDid }
    } finally {
      inFlight.set(flight, inFlight.get(flight) - 1)
      for (const f of files) rmSync(f.path, { force: true })
    }
  },

  async edit({ did, channel, rkey, markdown }) {
    const c = clientFor(did)
    const parsed = parseMarkdown(markdown ?? '')
    editedKeys.set(keyOf(did, channel, rkey), Date.now())
    await c.channel(channel).message(rkey).edit({ text: parsed.text, facets: parsed.facets })
    return {}
  },

  async delete({ did, channel, rkey }) {
    await clientFor(did).channel(channel).message(rkey).delete()
    return {}
  },

  // emoji is a Unicode emoji, or a custom emoji's at-uri (then sent with its name and a
  // customEmoji ref, as Colibri's own app does).
  async react({ did, channel, rkey, author, emoji }) {
    const ref = clientFor(did).channel(channel).message(rkey, author)
    const r = await reactionEmojiArgs(did, emoji)
    if (!r.customEmoji) {
      await ref.react(r.emoji)
      return {}
    }
    // message.react() takes a string only; the outbox it writes to takes the customEmoji ref too.
    const ticket = ref.context.outbox.enqueue({
      t: 'react', channel: ref.channel.ref, rkey: ref.rkey, emoji: r.emoji, customEmoji: r.customEmoji, add: true, author: ref.authorDid,
    })
    try {
      await ticket.settled
    } catch (e) {
      ref.context.outbox.discard(ticket.seq)
      throw e
    }
    return {}
  },

  async unreact({ did, channel, rkey, author, emoji }) {
    const r = await reactionEmojiArgs(did, emoji)
    await clientFor(did).channel(channel).message(rkey, author).unreact(r.emoji)
    return {}
  },

  // Downloads an attachment or avatar from the AppView's blob proxy into a temporary file.
  async download({ did, url }) {
    const c = clientFor(did)
    const u = new URL(url)
    let blob
    const nsid = u.pathname.match(/\/xrpc\/([^/?]+)/)?.[1]
    // A blob straight from a PDS (custom emoji images): fetched as is, not through the AppView.
    const fromPds = [...pdsCache.values()].some((p) => u.origin === new URL(p).origin)
    // Large files sometimes get cut off ("terminated"): try again a few times.
    for (let attempt = 1; ; attempt++) {
      try {
        if (nsid && !fromPds) blob = await c.transport.appViewBlob(nsid, Object.fromEntries(u.searchParams))
        else {
          const res = await fetch(u)
          if (!res.ok) throw new RPCError('download_failed', `${res.status} for ${u.host}`)
          blob = await res.blob()
        }
        break
      } catch (e) {
        if (attempt >= 4 || e instanceof RPCError) throw e
        log('warn', 'Download failed, retrying', { attempt, error: String(e?.message ?? e) })
        await new Promise((r) => setTimeout(r, 1000 * attempt))
      }
    }
    const path = join(DATA, 'tmp', randomUUID())
    writeFileSync(path, Buffer.from(await blob.arrayBuffer()), { mode: 0o600 })
    return { path, mimeType: blob.type || null, size: blob.size }
  },

  async markRead({ did, channel, placement }) {
    const c = clientFor(did)
    await c.transport.appViewProcedure('social.colibri.beta.channel.putReadCursors', { body: { cursors: [{ channel, placement }] } }).catch(() => {})
    return {}
  },

  ping: () => ({ ok: true }),
}

function readFile(f) {
  const data = readFileSync(f.path)
  return new File([data], f.name || 'file', { type: f.mimeType || 'application/octet-stream' })
}

// ---------- main loop ----------

// Temporary downloads the bridge did not clean up (it crashed): older than an hour.
for (const f of readdirSync(join(DATA, 'tmp'))) {
  try { const p = join(DATA, 'tmp', f); if (Date.now() - statSync(p).mtimeMs > 3600_000) rmSync(p, { force: true }) } catch {}
}
setInterval(() => { for (const [k, p] of pending) if (Date.now() - p.at > 900_000) pending.delete(k) }, 60_000).unref()

startHTTP()

const rl = createInterface({ input: process.stdin })
rl.on('line', async (line) => {
  if (!line.trim()) return
  let req
  try { req = JSON.parse(line) } catch { return log('error', 'Bad request line') }
  const fn = methods[req.method]
  try {
    if (!fn) throw new RPCError('unknown_method', `Unknown method ${req.method}`)
    const result = await fn(req.params ?? {})
    send({ id: req.id, result: result ?? {} })
  } catch (e) {
    const code = e?.code && typeof e.code === 'string' ? e.code : (e?.name ?? 'error')
    send({ id: req.id, error: { code, message: String(e?.message ?? e) } })
  }
})
rl.on('close', () => { for (const c of clients.values()) c.close(); process.exit(0) })
process.on('unhandledRejection', (e) => log('error', 'Unhandled rejection', { error: String(e?.stack ?? e) }))
log('info', 'Colibri sidecar ready', { appView: APPVIEW, oauth: PUBLIC_URL ? 'confidential' : 'loopback' })
send({ event: 'ready', login: '', data: { scope: SCOPE } })
