import type { Register } from 'claude-code'

// mako's Claude Code mod. All of it goes over MAKO_LIVE_SOCKET:
//
// 1. Live chat: streams each step of a turn, the main conversation's and
//    subagents', as it is written (/live).
// 2. The link: one long poll (/poll) that brings what the daemon has for the
//    session. Messages of other agents are handed to Claude in order through
//    $.prompt.submit, those that came while one waited its turn as one prompt,
//    each batch acknowledged only once it went in (/messages/ack). Requests
//    are carried out and replied to (/reply): a side question, answered by
//    $.model.fork off the conversation, as /btw's is; a control to set; the
//    slash commands to list. Each poll names the last message and request
//    taken, so one cut short loses nothing and nothing comes twice.
// 3. How the session stands, the permission mode and whether a turn runs,
//    told as it changes (/state) and again with every poll.
// 4. The status bar's count of subagents, and the /mako command.
// 5. Prompt suggestions, forwarded to Mako's composer (/suggestion).
// 6. Follow-ups: a prompt typed while a turn runs goes into that turn, even
//    with Claude Code's own queue key. Mako's follow-up setting may have it
//    held for the next turn instead, which this does (/follow-up).

// The pieces gathered between sends, at most this long apart.
const BATCH_MS = 60

// Long-poll wait duration (kept safely under the 30s $.http.fetch limit).
const POLL_WAIT_SECONDS = 20

// Retry backoff after a transient transport error.
const POLL_ERROR_MS = 2000

// The most text handed over as one prompt, past its first message: the daemon's
// deliveryBatch.
const DELIVERY_BATCH = 64 << 10

// Between one poll and the next.
const POLL_GAP_MS = 50

// A piece: text, the start of a thinking block (its words stay here), a
// tool call begun, or a piece of the call's arguments as JSON.
type Piece = { k: 'text' | 'thinking' | 'tool' | 'input'; i: number; t?: string; n?: string }

type PollResponse = {
  child_status?: string
  message?: { last_id: number; prompt: string; summary?: string }
  requests?: Request[]
}

// Request is what the daemon asks for. It may come again to a later load of
// this mod, so doing one twice must do no harm.
type Request =
  | { id: number; kind: 'fork'; prompt: string }
  | { id: number; kind: 'set'; setting: 'model' | 'effort' | 'fast'; value: string }
  | { id: number; kind: 'commands' }

// Reply is what came of a request: text, or the reason there is none. type
// says a setting was left alone, for the daemon to type its command.
type Reply = {
  text?: string
  reason?: string
  type?: true
  commands?: { name: string; description?: string; source?: string; plugin?: string }[]
}

// SessionState is how the session stands, each part with when it became so,
// in microseconds and never twice the same.
type SessionState = {
  mode?: string
  mode_at?: number
  turn?: 'running' | 'aborted' | 'ended'
  turn_at?: number
}

type FollowUpResponse = {
  queue?: boolean
}

type StatusResponse = {
  summary?: string
  child_status?: string
}

type PendingDelivery = {
  lastId: number
  text: string
  summary: string
  toasted?: boolean
}

type Creds = { session: string; socket: string; token: string }

let liveCreds: Creds | null = null
// linked is whether the poll loop runs: from the first session.start until
// the daemon knows the session no more. /clear ends a session and starts
// none, and the loop goes on through it.
let linked = false
// The last message and request taken off the polls.
let messageCursor = 0
let requestCursor = 0
let deliverQueue: PendingDelivery[] = []
let delivering = false
let waitingForTurnComplete = false
let lastChildStatus = ''
const sessionState: SessionState = {}
let stateQueue: Promise<unknown> = Promise.resolve()
let lastStamp = 0
// Suggestion updates go out one at a time, in order, so a clear sent as a
// turn starts can never land before the suggestion it replaces.
let suggestionQueue: Promise<unknown> = Promise.resolve()
// lastSuggestion is the update last queued, null when the daemon may not
// hold it because a send failed, so that the next goes out whatever it is.
let lastSuggestion: string | null = ''
// suggestionGen counts the prompts submitted and the turns started, so a
// suggestion offered before one of them is not sent after it.
let suggestionGen = 0

// sha256Hex16 is the first 16 bytes of input's SHA-256 in hex, as Go's
// liveTokenFile names a session's token file.
async function sha256Hex16(input: string): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(input))
  return Array.from(new Uint8Array(digest, 0, 16), b => b.toString(16).padStart(2, '0')).join('')
}

async function liveTokenPath(socket: string, session: string): Promise<string> {
  const sep = Math.max(socket.lastIndexOf('/'), socket.lastIndexOf('\\'))
  if (sep < 0) {
    return ''
  }
  const join = socket[sep]!
  return `${socket.slice(0, sep)}${join}live-tokens${join}${await sha256Hex16(session)}`
}

async function readCreds($: any): Promise<Creds | null> {
  const session = await $.env.get('MAKO_SESSION')
  const socket = await $.env.get('MAKO_LIVE_SOCKET')
  if (!session || !socket) {
    return null
  }
  let token = await $.env.get('MAKO_LIVE_TOKEN')
  if (!token) {
    const tokenPath = await liveTokenPath(socket, session)
    if (tokenPath) {
      try {
        token = (await $.fs.read(tokenPath)).trim()
      } catch {
        return null
      }
    }
  }
  if (!token) {
    return null
  }
  return { session, socket, token }
}

function isRetryableSubmitReason(reason: string): boolean {
  return (
    reason.includes('the session was stopped and nobody has sent input since') ||
    reason.includes('was removed from the queue before it ran')
  )
}

function updateChildStatus($: any, nextStatus: string) {
  if (nextStatus === lastChildStatus) {
    return
  }
  lastChildStatus = nextStatus
  try {
    $.ui.status(nextStatus)
  } catch {
    // Non-interactive surface or unavailable status bar.
  }
}

// post sends body to the daemon as the session's own; null when the daemon
// cannot be reached.
async function post($: any, creds: Creds, path: string, body: object): Promise<any | null> {
  try {
    return await $.http.fetch(`http://mako${path}`, {
      method: 'POST',
      body: JSON.stringify({ session: creds.session, token: creds.token, ...body }),
      socketPath: creds.socket,
    })
  } catch {
    return null
  }
}

// tellState records what of the session's state changed and tells the daemon,
// one change at a time and in order. One that does not arrive goes with the
// next poll.
function tellState($: any, change: Pick<SessionState, 'mode' | 'turn'>) {
  lastStamp = Math.max(Date.now() * 1000, lastStamp + 1)
  if (change.mode) {
    Object.assign(sessionState, { mode: change.mode, mode_at: lastStamp })
  }
  if (change.turn) {
    Object.assign(sessionState, { turn: change.turn, turn_at: lastStamp })
  }
  const state = { ...sessionState }
  stateQueue = stateQueue.then(async () => {
    const creds = await currentCreds($)
    if (creds) {
      await post($, creds, '/state', state)
    }
  })
}

// setSuggestion queues text, "" to clear, as the session's suggestion,
// unless it is the one last queued.
function setSuggestion($: any, creds: Creds, text: string) {
  if (text === lastSuggestion) {
    return
  }
  lastSuggestion = text
  suggestionQueue = suggestionQueue.then(async () => {
    if (!(await post($, creds, '/suggestion', { text }))?.ok && lastSuggestion === text) {
      lastSuggestion = null
    }
  })
}

// currentCreds is the session's live credentials, or null when this is not
// a Mako session or they cannot be read: a hook that gates the prompt must
// not fail for want of them.
async function currentCreds($: any): Promise<Creds | null> {
  liveCreds ??= await readCreds($).catch(() => null)
  return liveCreds
}

// clearSuggestion clears the session's suggestion as a prompt goes in or a
// turn starts, and stales any suggestion still on its way.
async function clearSuggestion($: any) {
  suggestionGen++
  const creds = await currentCreds($)
  if (creds) {
    setSuggestion($, creds, '')
  }
}

// handedOver is the last message handed to the session, kept by the engine so
// that it outlives this load of the mod: a prompt the last load submitted and
// did not hear of again still goes in, and is not to be submitted twice.
async function handedOver($: any): Promise<number> {
  try {
    const { value } = await $.state.get({ plugin: 'mako-live', key: 'handedOver' })
    return typeof value === 'number' ? value : 0
  } catch {
    return 0
  }
}

async function setHandedOver($: any, id: number) {
  try {
    await $.state.set({ plugin: 'mako-live', key: 'handedOver' }, id)
  } catch {
    // Without it, a reload while a message waits its turn delivers it again.
  }
}

// nextDelivery is how many of the queue, from its head, go in as one prompt. A
// submit waits until the running turn is over, and each is a turn of its own:
// what came meanwhile, handed over one by one, would be answered one by one.
function nextDelivery(): number {
  let size = 0
  const past = deliverQueue.findIndex((d, i) => (size += d.text.length) > DELIVERY_BATCH && i > 0)
  return past < 0 ? deliverQueue.length : past
}

async function drainDeliveries($: any, creds: Creds) {
  if (delivering || waitingForTurnComplete) {
    return
  }
  delivering = true
  try {
    while (!waitingForTurnComplete && deliverQueue.length > 0) {
      const batch = deliverQueue.slice(0, nextDelivery())
      const lastId = batch[batch.length - 1]!.lastId
      const untold = batch.filter(d => d.summary && !d.toasted)
      if (untold.length > 0) {
        batch.forEach(d => (d.toasted = true))
        try {
          $.ui.toast(untold.length === 1 ? untold[0]!.summary : `${untold[0]!.summary}, and more`)
        } catch {
          // Non-interactive surface or unavailable toast.
        }
      }
      const before = await handedOver($)
      await setHandedOver($, lastId)
      let reason = ''
      try {
        const result = await $.prompt.submit({ text: batch.map(d => d.text).join('\n\n') })
        reason = result?.drop ?? ''
      } catch (err: any) {
        reason = String(err?.message ?? err ?? '')
      }
      if (!reason) {
        deliverQueue.splice(0, batch.length)
        // One the daemon does not hear of stays unacknowledged there, and is
        // acknowledged with the next.
        await post($, creds, '/messages/ack', { ack_through: lastId })
        continue
      }
      await setHandedOver($, before)
      if (isRetryableSubmitReason(reason)) {
        // Keep the batch at the front so later batches stay strictly behind it
        // and cannot ack past an undelivered message.
        waitingForTurnComplete = true
        break
      }
      // Permanent refusal (e.g. --max-turns): drop from local queue without acking.
      deliverQueue.splice(0, batch.length)
    }
  } finally {
    delivering = false
  }
}

// link starts the poll loop, once, taking up where the last load of this mod
// left off.
async function link($: any, creds: Creds) {
  if (linked) {
    return
  }
  linked = true
  messageCursor = Math.max(messageCursor, await handedOver($))
  if (messageCursor > 0) {
    await post($, creds, '/messages/ack', { ack_through: messageCursor })
  }
  schedulePoll($, creds, 100)
}

function schedulePoll($: any, creds: Creds, delayMs: number) {
  $.clock.after(delayMs, async () => {
    const next = await poll($, creds).catch(() => POLL_ERROR_MS)
    if (next === null) {
      linked = false
      return
    }
    schedulePoll($, creds, next)
  })
}

// poll waits once for what the daemon has and sets about it: how long until
// the next poll, or null when the daemon wants no more of them.
async function poll($: any, creds: Creds): Promise<number | null> {
  const res = await post($, creds, '/poll', {
    ...sessionState,
    after_message: messageCursor,
    after_request: requestCursor,
    wait_seconds: POLL_WAIT_SECONDS,
  })
  if (res?.status === 404 || res?.status === 403) {
    return null
  }
  if (!res?.ok) {
    return POLL_ERROR_MS
  }
  const data = JSON.parse(res.text || '{}') as PollResponse
  updateChildStatus($, data.child_status ?? '')
  // None of it is awaited: the next poll goes out meanwhile, which tells the
  // daemon the session is still there.
  for (const request of data.requests ?? []) {
    if (request.id > requestCursor) {
      requestCursor = request.id
      void carryOut($, creds, request)
    }
  }
  const message = data.message
  if (message && message.last_id > messageCursor) {
    messageCursor = message.last_id
    deliverQueue.push({
      lastId: message.last_id,
      text: message.prompt,
      summary: message.summary ?? 'Mako message received',
    })
    void drainDeliveries($, creds)
  }
  return POLL_GAP_MS
}

async function carryOut($: any, creds: Creds, request: Request) {
  let reply: Reply
  try {
    switch (request.kind) {
      case 'fork':
        reply = await forkAnswer($, request.prompt)
        break
      case 'set':
        reply = await applySetting($, request.setting, request.value)
        break
      case 'commands':
        reply = { commands: await listCommands($) }
        break
      default:
        reply = { reason: 'unknown request' }
    }
  } catch (err: any) {
    reply = { reason: errorText(err) || 'failed' }
  }
  // The daemon gives up on a request whose reply never comes.
  await post($, creds, '/reply', { id: request.id, ...reply })
}

function errorText(err: any): string {
  return String(err?.message ?? err ?? '')
}

async function listCommands($: any): Promise<Reply['commands']> {
  const list = (await $.command.list()) as NonNullable<Reply['commands']>
  return list.map(({ name, description, source, plugin }) => ({ name, description, source, plugin }))
}

// applySetting sets one of the session's controls, or leaves it to be typed.
//
// The model is a row of /config, which changes it at once, mid-turn too, with
// nothing asked and nothing in the conversation. Effort and fast mode have
// none, and $.command.run waits for the session to be idle, where the command
// typed takes effect in the running turn: so they are run when idle, and typed
// otherwise, unless that would send what the user is still writing.
async function applySetting($: any, setting: string, value: string): Promise<Reply> {
  if (setting === 'model') {
    let set: { value?: unknown; deny?: string }
    try {
      set = await $.config.set({ key: 'model', value })
    } catch {
      return { type: true } // a version without the row
    }
    if (set.deny) {
      // The row takes the menu's models, and /model any the account has.
      return set.deny.startsWith('takes one of') ? { type: true } : { reason: set.deny }
    }
    return { text: await $.session.model().catch(() => value) }
  }
  let status: string | undefined
  try {
    status = (await $.session.info()).state?.status
  } catch {
    // A version that does not say.
  }
  if (status === 'waiting') {
    return { reason: 'the session waits on an answer' }
  }
  if (status !== 'idle') {
    const box = await $.prompt.read().catch(() => null)
    return box?.text ? { reason: 'text not yet sent stands at the prompt' } : { type: true }
  }
  try {
    await $.command.run({ command: setting, args: value })
  } catch (err: any) {
    const reason = errorText(err)
    // Interrupted by the user, who wants it no more; else it was refused.
    return reason.includes('removed from the queue') ? { reason } : { type: true }
  }
  return {}
}

// forkAnswer answers prompt over the session's own conversation: the reply's
// text, or why there is none. A reply with no text is asked for once more:
// a fork taken while a turn runs sometimes says nothing.
async function forkAnswer($: any, prompt: string): Promise<{ text?: string; reason?: string }> {
  let reason = 'empty-reply'
  for (let attempt = 0; attempt < 2; attempt++) {
    try {
      const r = await $.model.fork({ prompt })
      if (r?.isAnswered && typeof r.text === 'string' && r.text.trim()) {
        return { text: r.text }
      }
      reason = String(r?.reason ?? 'empty-reply')
    } catch (err: any) {
      return { reason: String(err?.message ?? err ?? 'fork failed') }
    }
    if (reason !== 'empty-reply') {
      break
    }
  }
  return { reason }
}

async function fetchMakoStatus($: any, creds: Creds): Promise<string> {
  const res = await post($, creds, '/mako/status', {})
  if (!res?.ok) {
    return `Mako status unavailable (${res ? `HTTP ${res.status}` : 'unreachable'})`
  }
  const data = JSON.parse(res.text || '{}') as StatusResponse
  updateChildStatus($, data.child_status ?? '')
  return data.summary || 'No active Mako agents.'
}

// queuesFollowUp asks the daemon whether a prompt sent into a running turn is
// held for the next one. other is whether it was sent with the queue key.
async function queuesFollowUp($: any, other: boolean): Promise<boolean> {
  const creds = await currentCreds($)
  if (!creds) {
    return false
  }
  const res = await post($, creds, '/follow-up', { other })
  return !!res?.ok && (JSON.parse(res.text || '{}') as FollowUpResponse).queue === true
}

// queueForNextTurn submits text again, to wait until the running turn is over.
// The prompt it stands in for is dropped, which gives its text back to the
// prompt box: it is taken out again, less anything typed since. Text the
// session does not take in the end returns to the box.
function queueForNextTurn($: any, text: string) {
  const restore = () => $.prompt.fill({ text, mode: 'append' })
  // A submit made while the prompt.submit hook runs is refused.
  $.clock.after(50, async () => {
    $.prompt.submit({ text, asUser: true }).then(
      (result: any) => (result?.drop === undefined ? undefined : restore()),
      restore,
    )
    const box = await $.prompt.read()
    if (box.text.startsWith(text)) {
      await $.prompt.fill({ text: box.text.slice(text.length), mode: 'replace' })
    }
  })
}

export const register: Register = on => {
  on('session.start', async ($, e, next) => {
    const creds = await currentCreds($)
    if (creds) {
      const mode = await $.state.get({ plugin: 'engine', key: 'mode' }).catch(() => undefined)
      if (mode?.value && !sessionState.mode) {
        tellState($, { mode: String(mode.value) })
      }
      await link($, creds)
      try {
        await $.command.register({
          name: 'mako',
          description: 'Show Mako project agents and pending messages',
        })
      } catch {
        // Ignore if /mako is already registered by another plugin.
      }
    }
    return next(e)
  })

  on('state.set', { plugin: 'engine', key: 'mode' }, ($, e, next) => {
    if (e.value) {
      tellState($, { mode: String(e.value) })
    }
    return next(e)
  })

  on('command.run', { command: 'mako' }, async ($, _e) => {
    const creds = await currentCreds($)
    if (!creds) {
      return { text: 'Mako session is not active.', isTextDisplayOnly: true }
    }
    const summary = await fetchMakoStatus($, creds)
    return { text: summary, isTextDisplayOnly: true }
  })

  // A subagent's turn leaves the main prompt, and its suggestion, as they are.
  on('turn.start', async ($, e, next) => {
    if (!e?.agentId) {
      tellState($, { turn: 'running' })
      await clearSuggestion($).catch(() => undefined)
    }
    return next(e)
  })

  // Clearing the suggestion never stands in the prompt's way: should the hook
  // fail, the prompt goes on as the hook would have sent it.
  on('prompt.submit', async ($, e, next) => {
    await clearSuggestion($).catch(() => undefined)
    const isTyped = e.origin?.kind === 'composer' || e.origin?.kind === 'bridge'
    if (!isTyped || !e.turnId || e.command || e.isMeta) {
      return next(e)
    }
    if (!(await queuesFollowUp($, e.wait).catch(() => false))) {
      return next(e)
    }
    if (e.attachments?.length) {
      $.ui.toast('Messages with attachments cannot be queued; sent now')
      return next(e)
    }
    queueForNextTurn($, e.text)
    return { drop: `Queued for the next turn: ${e.text}` }
  }).catch(($, e, next) => next(e))

  on('prompt.suggest', async ($, e, next) => {
    const gen = suggestionGen
    const res = await next(e)
    if (res?.isShown === false || gen !== suggestionGen) {
      return res
    }
    const text = typeof e?.text === 'string' ? e.text.trim() : ''
    const creds = text ? await currentCreds($) : null
    if (creds && gen === suggestionGen) {
      setSuggestion($, creds, text)
    }
    return res
  })

  on('turn.complete', async ($, e, next) => {
    if (!e?.agentId) {
      tellState($, { turn: e?.reason === 'aborted' ? 'aborted' : 'ended' })
    }
    const creds = liveCreds
    if (creds && deliverQueue.length > 0) {
      waitingForTurnComplete = false
      void drainDeliveries($, creds)
    }
    return next(e)
  })

  on('turn.step', async function* ($, e, next) {
    const creds = await currentCreds($)
    const stream = next(e)
    if (!creds) {
      return yield* stream
    }
    const agent = e.agentId ?? ''
    const step = `${e.turnId}:${e.index}`
    let pieces: Piece[] = []
    let sent = 0
    const thinking = new Set<number>()
    // One send at a time, in order; one that fails is dropped.
    let queue: Promise<unknown> = Promise.resolve()
    const send = (end: boolean) => {
      const body = { agent, step, end, pieces }
      pieces = []
      sent = Date.now()
      queue = queue.then(() => post($, creds, '/live', body))
    }
    send(false)
    try {
      for (;;) {
        const r = await stream.next()
        if (r.done) {
          return r.value
        }
        const c = r.value
        if (c.kind === 'text') {
          pieces.push({ k: 'text', i: c.index, t: c.text })
        } else if (c.kind === 'thinking' && !thinking.has(c.index)) {
          thinking.add(c.index)
          pieces.push({ k: 'thinking', i: c.index })
        } else if (c.kind === 'tool') {
          pieces.push({ k: 'tool', i: c.index, n: c.name })
        } else if (c.kind === 'input') {
          pieces.push({ k: 'input', i: c.index, t: c.json })
        }
        if (pieces.length > 0 && Date.now() - sent >= BATCH_MS) {
          send(false)
        }
        yield c
      }
    } finally {
      send(true)
    }
  })
}
