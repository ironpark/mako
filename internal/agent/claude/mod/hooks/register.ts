import type { Register } from 'claude-code'

// mako's Claude Code mod:
// 1. Live chat: streams each step of a turn (main conversation and subagents)
//    to the mako daemon over MAKO_LIVE_SOCKET.
// 2. Native agent messaging: long-polls the daemon over MAKO_LIVE_SOCKET for
//    incoming Mako teammate messages/notes/window events, delivers them in
//    strict FIFO order via $.prompt.submit, and acknowledges each batch only
//    after delivery succeeds (retrying on turn.complete if interrupted).
// 3. Live subagent status bar ($.ui.status) and /mako status command.
// 5. Side questions: long-polls the daemon over MAKO_LIVE_SOCKET for a side
//    question asked in Mako, answers it with $.model.fork (a reply over the
//    session's own conversation that calls no tool and is not added to it,
//    as /btw's is), and posts the answer back. Nothing is typed at the
//    prompt, so it is answered whatever the terminal shows.
// 4. Prompt suggestion forwarding: observes prompt.suggest and forwards
//    Claude Code's inline ghost text suggestions to Mako's composer, clearing
//    them on prompt.submit and turn.start.

// 6. Follow-ups: a prompt typed while a turn runs goes into that turn, even
//    with Claude Code's own queue key. Mako's follow-up setting may have it
//    held for the next turn instead, which this does.

// The pieces gathered between sends, at most this long apart.
const BATCH_MS = 60

// Long-poll wait duration (kept safely under the 30s $.http.fetch limit).
const POLL_WAIT_SECONDS = 20

// Retry backoff after a transient transport error.
const POLL_ERROR_MS = 2000

// A piece: text, the start of a thinking block (its words stay here), a
// tool call begun, or a piece of the call's arguments as JSON.
type Piece = { k: 'text' | 'thinking' | 'tool' | 'input'; i: number; t?: string; n?: string }

type PollResponse = {
  has_messages?: boolean
  last_id?: number
  count?: number
  prompt?: string
  summary?: string
  child_status?: string
}

type SidePollResponse = {
  id?: number
  prompt?: string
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

let pollStopped = false
let pollRunning = false
let submittedThrough = 0
let pollTimer: { cancel(): void } | null = null
let deliverQueue: PendingDelivery[] = []
let delivering = false
let waitingForTurnComplete = false
let lastChildStatus = ''
let liveCreds: Creds | null = null
let sidePollStopped = false
let sidePollRunning = false
let sidePollTimer: { cancel(): void } | null = null
// Suggestion updates go out one at a time, in order, so a clear sent as a
// turn starts can never land before the suggestion it replaces.
let suggestionQueue: Promise<unknown> = Promise.resolve()
// lastSuggestion is the update last queued, null when the daemon may not
// hold it because a send failed, so that the next goes out whatever it is.
let lastSuggestion: string | null = ''
// suggestionGen counts the prompts submitted and the turns started, so a
// suggestion offered before one of them is not sent after it.
let suggestionGen = 0

// Pure-TS UTF-8 + FIPS 180-4 SHA-256 returning the first 16 bytes (32 lowercase
// hex chars), matching Go's liveTokenFile(run, session).
const SHA256_K = [
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]

function utf8Bytes(s: string): number[] {
  const out: number[] = []
  for (let i = 0; i < s.length; i++) {
    let cp = s.charCodeAt(i)
    if (cp >= 0xd800 && cp <= 0xdbff && i + 1 < s.length) {
      const lo = s.charCodeAt(i + 1)
      if (lo >= 0xdc00 && lo <= 0xdfff) {
        cp = ((cp - 0xd800) << 10) + (lo - 0xdc00) + 0x10000
        i++
      }
    }
    if (cp < 0x80) {
      out.push(cp)
    } else if (cp < 0x800) {
      out.push(0xc0 | (cp >> 6), 0x80 | (cp & 0x3f))
    } else if (cp < 0x10000) {
      out.push(0xe0 | (cp >> 12), 0x80 | ((cp >> 6) & 0x3f), 0x80 | (cp & 0x3f))
    } else {
      out.push(
        0xf0 | (cp >> 18),
        0x80 | ((cp >> 12) & 0x3f),
        0x80 | ((cp >> 6) & 0x3f),
        0x80 | (cp & 0x3f),
      )
    }
  }
  return out
}

function sha256Hex16(input: string): string {
  const bytes = utf8Bytes(input)
  const bitLen = bytes.length * 8
  bytes.push(0x80)
  while (bytes.length % 64 !== 56) {
    bytes.push(0)
  }
  const hiLen = Math.floor(bitLen / 0x100000000)
  const loLen = bitLen >>> 0
  bytes.push(
    (hiLen >>> 24) & 0xff,
    (hiLen >>> 16) & 0xff,
    (hiLen >>> 8) & 0xff,
    hiLen & 0xff,
    (loLen >>> 24) & 0xff,
    (loLen >>> 16) & 0xff,
    (loLen >>> 8) & 0xff,
    loLen & 0xff,
  )

  let h0 = 0x6a09e667
  let h1 = 0xbb67ae85
  let h2 = 0x3c6ef372
  let h3 = 0xa54ff53a
  let h4 = 0x510e527f
  let h5 = 0x9b05688c
  let h6 = 0x1f83d9ab
  let h7 = 0x5be0cd19
  const w = new Int32Array(64)

  for (let off = 0; off < bytes.length; off += 64) {
    for (let i = 0; i < 16; i++) {
      const j = off + i * 4
      w[i] = (bytes[j]! << 24) | (bytes[j + 1]! << 16) | (bytes[j + 2]! << 8) | bytes[j + 3]!
    }
    for (let i = 16; i < 64; i++) {
      const s0 = ((w[i - 15]! >>> 7) | (w[i - 15]! << 25)) ^ ((w[i - 15]! >>> 18) | (w[i - 15]! << 14)) ^ (w[i - 15]! >>> 3)
      const s1 = ((w[i - 2]! >>> 17) | (w[i - 2]! << 15)) ^ ((w[i - 2]! >>> 19) | (w[i - 2]! << 13)) ^ (w[i - 2]! >>> 10)
      w[i] = (w[i - 16]! + s0 + w[i - 7]! + s1) | 0
    }
    let a = h0
    let b = h1
    let c = h2
    let d = h3
    let e = h4
    let f = h5
    let g = h6
    let h = h7
    for (let i = 0; i < 64; i++) {
      const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7))
      const ch = (e & f) ^ (~e & g)
      const t1 = (h + S1 + ch + SHA256_K[i]! + w[i]!) | 0
      const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10))
      const maj = (a & b) ^ (a & c) ^ (b & c)
      const t2 = (S0 + maj) | 0
      h = g
      g = f
      f = e
      e = (d + t1) | 0
      d = c
      c = b
      b = a
      a = (t1 + t2) | 0
    }
    h0 = (h0 + a) | 0
    h1 = (h1 + b) | 0
    h2 = (h2 + c) | 0
    h3 = (h3 + d) | 0
    h4 = (h4 + e) | 0
    h5 = (h5 + f) | 0
    h6 = (h6 + g) | 0
    h7 = (h7 + h) | 0
  }

  return [h0, h1, h2, h3].map(v => (v >>> 0).toString(16).padStart(8, '0')).join('')
}

function liveTokenPath(socket: string, session: string): string {
  const sep = Math.max(socket.lastIndexOf('/'), socket.lastIndexOf('\\'))
  if (sep < 0) {
    return ''
  }
  const join = socket[sep]!
  return `${socket.slice(0, sep)}${join}live-tokens${join}${sha256Hex16(session)}`
}

async function readCreds($: any): Promise<Creds | null> {
  const session = await $.env.get('MAKO_SESSION')
  const socket = await $.env.get('MAKO_LIVE_SOCKET')
  if (!session || !socket) {
    return null
  }
  let token = await $.env.get('MAKO_LIVE_TOKEN')
  if (!token) {
    const tokenPath = liveTokenPath(socket, session)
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

// postSuggestion sends text as the session's suggestion, reporting whether
// the daemon took it.
async function postSuggestion($: any, creds: Creds, text: string): Promise<boolean> {
  try {
    const res = await $.http.fetch('http://mako/suggestion', {
      method: 'POST',
      body: JSON.stringify({
        session: creds.session,
        token: creds.token,
        text,
      }),
      socketPath: creds.socket,
    })
    return !!res?.ok
  } catch {
    // Non-fatal if the daemon socket is temporarily unreachable.
    return false
  }
}

// setSuggestion queues text, "" to clear, as the session's suggestion,
// unless it is the one last queued.
function setSuggestion($: any, creds: Creds, text: string) {
  if (text === lastSuggestion) {
    return
  }
  lastSuggestion = text
  suggestionQueue = suggestionQueue.then(async () => {
    if (!(await postSuggestion($, creds, text)) && lastSuggestion === text) {
      lastSuggestion = null
    }
  })
}

// currentCreds is the session's live credentials, or null when this is not
// a Mako session or they cannot be read: a hook that gates the prompt must
// not fail for want of them.
async function currentCreds($: any): Promise<Creds | null> {
  if (liveCreds) {
    return liveCreds
  }
  return readCreds($).catch(() => null)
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

async function ackMessages($: any, creds: Creds, ackThrough: number) {
  try {
    await $.http.fetch('http://mako/messages/ack', {
      method: 'POST',
      body: JSON.stringify({
        session: creds.session,
        token: creds.token,
        ack_through: ackThrough,
      }),
      socketPath: creds.socket,
    })
  } catch {
    // Daemon will keep it unacknowledged if unreachable.
  }
}

async function drainDeliveries($: any, creds: Creds) {
  if (delivering || waitingForTurnComplete || pollStopped) {
    return
  }
  delivering = true
  try {
    while (!pollStopped && !waitingForTurnComplete && deliverQueue.length > 0) {
      const head = deliverQueue[0]
      if (!head) {
        break
      }
      if (head.summary && !head.toasted) {
        head.toasted = true
        try {
          $.ui.toast(head.summary)
        } catch {
          // Non-interactive surface or unavailable toast.
        }
      }
      let reason = ''
      try {
        const result = await $.prompt.submit({ text: head.text })
        reason = result?.drop ?? ''
      } catch (err: any) {
        reason = String(err?.message ?? err ?? '')
      }
      if (!reason) {
        deliverQueue.shift()
        await ackMessages($, creds, head.lastId)
        continue
      }
      if (isRetryableSubmitReason(reason)) {
        // Keep head at the front so later batches stay strictly behind it
        // and cannot ack past an undelivered message.
        waitingForTurnComplete = true
        break
      }
      // Permanent refusal (e.g. --max-turns): drop from local queue without acking.
      deliverQueue.shift()
    }
  } finally {
    delivering = false
  }
}

function scheduleNextPoll($: any, delayMs: number) {
  if (pollStopped) {
    return
  }
  pollTimer = $.clock.after(delayMs, () => {
    pollTimer = null
    void pollOnce($)
  })
}

async function pollOnce($: any) {
  if (pollStopped || pollRunning) {
    return
  }
  const creds = liveCreds
  if (!creds) {
    return
  }
  pollRunning = true
  let nextDelay = 50
  try {
    const res = await $.http.fetch('http://mako/messages/poll', {
      method: 'POST',
      body: JSON.stringify({
        session: creds.session,
        token: creds.token,
        after_id: submittedThrough,
        wait_seconds: POLL_WAIT_SECONDS,
      }),
      socketPath: creds.socket,
    })
    if (res.status === 404 || res.status === 403) {
      pollStopped = true
      return
    }
    if (!res.ok) {
      nextDelay = POLL_ERROR_MS
      return
    }
    const data = JSON.parse(res.text || '{}') as PollResponse
    updateChildStatus($, data.child_status ?? '')
    if (data.has_messages && data.prompt && data.last_id && data.last_id > submittedThrough) {
      submittedThrough = data.last_id
      deliverQueue.push({
        lastId: data.last_id,
        text: data.prompt,
        summary: data.summary ?? 'Mako message received',
      })
      void drainDeliveries($, creds)
    }
  } catch {
    nextDelay = POLL_ERROR_MS
  } finally {
    pollRunning = false
    if (!pollStopped) {
      scheduleNextPoll($, nextDelay)
    }
  }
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

// answerSide answers the side question the daemon handed out as id, and
// posts what came of it: the daemon asks another way when there is no text.
async function answerSide($: any, creds: Creds, id: number, prompt: string) {
  const answer = await forkAnswer($, prompt)
  try {
    await $.http.fetch('http://mako/side/answer', {
      method: 'POST',
      body: JSON.stringify({ session: creds.session, token: creds.token, id, ...answer }),
      socketPath: creds.socket,
    })
  } catch {
    // The daemon gives up on a question whose answer never comes.
  }
}

function scheduleNextSidePoll($: any, delayMs: number) {
  if (sidePollStopped) {
    return
  }
  sidePollTimer = $.clock.after(delayMs, () => {
    sidePollTimer = null
    void sidePollOnce($)
  })
}

async function sidePollOnce($: any) {
  if (sidePollStopped || sidePollRunning) {
    return
  }
  const creds = liveCreds
  if (!creds) {
    return
  }
  sidePollRunning = true
  let nextDelay = 50
  try {
    const res = await $.http.fetch('http://mako/side/poll', {
      method: 'POST',
      body: JSON.stringify({
        session: creds.session,
        token: creds.token,
        wait_seconds: POLL_WAIT_SECONDS,
      }),
      socketPath: creds.socket,
    })
    // 404 is also a daemon that takes no side questions this way.
    if (res.status === 404 || res.status === 403) {
      sidePollStopped = true
      return
    }
    if (!res.ok) {
      nextDelay = POLL_ERROR_MS
      return
    }
    const data = JSON.parse(res.text || '{}') as SidePollResponse
    if (data.id && data.prompt) {
      // Not awaited: the poll goes on while the fork answers, so the daemon
      // sees the mod still listening.
      void answerSide($, creds, data.id, data.prompt)
    }
  } catch {
    nextDelay = POLL_ERROR_MS
  } finally {
    sidePollRunning = false
    if (!sidePollStopped) {
      scheduleNextSidePoll($, nextDelay)
    }
  }
}

async function fetchMakoStatus($: any, creds: Creds): Promise<string> {
  try {
    const res = await $.http.fetch('http://mako/mako/status', {
      method: 'POST',
      body: JSON.stringify({ session: creds.session, token: creds.token }),
      socketPath: creds.socket,
    })
    if (!res.ok) {
      return `Mako status unavailable (HTTP ${res.status})`
    }
    const data = JSON.parse(res.text || '{}') as StatusResponse
    updateChildStatus($, data.child_status ?? '')
    return data.summary || 'No active Mako agents.'
  } catch (err: any) {
    return `Mako status error: ${String(err?.message ?? err ?? 'unreachable')}`
  }
}

// queuesFollowUp asks the daemon whether a prompt sent into a running turn is
// held for the next one. other is whether it was sent with the queue key.
async function queuesFollowUp($: any, other: boolean): Promise<boolean> {
  const creds = await currentCreds($)
  if (!creds) {
    return false
  }
  const res = await $.http.fetch('http://mako/follow-up', {
    method: 'POST',
    body: JSON.stringify({ session: creds.session, token: creds.token, other }),
    socketPath: creds.socket,
  })
  return res.ok && (JSON.parse(res.text || '{}') as FollowUpResponse).queue === true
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
    const creds = await readCreds($)
    if (creds) {
      liveCreds = creds
      pollStopped = false
      waitingForTurnComplete = false
      submittedThrough = 0
      deliverQueue = []
      lastChildStatus = ''
      lastSuggestion = ''
      scheduleNextPoll($, 100)
      sidePollStopped = false
      scheduleNextSidePoll($, 100)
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

  on('command.run', { command: 'mako' }, async ($, _e) => {
    const creds = liveCreds ?? (await readCreds($))
    if (!creds) {
      return { text: 'Mako session is not active.', isTextDisplayOnly: true }
    }
    const summary = await fetchMakoStatus($, creds)
    return { text: summary, isTextDisplayOnly: true }
  })

  on('session.end', async ($, e, next) => {
    pollStopped = true
    if (pollTimer) {
      pollTimer.cancel()
      pollTimer = null
    }
    sidePollStopped = true
    if (sidePollTimer) {
      sidePollTimer.cancel()
      sidePollTimer = null
    }
    return next(e)
  })

  // A subagent's turn leaves the main prompt, and its suggestion, as they are.
  on('turn.start', async ($, e, next) => {
    if (!e?.agentId) {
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
    const creds = liveCreds
    if (creds && deliverQueue.length > 0) {
      waitingForTurnComplete = false
      void drainDeliveries($, creds)
    }
    return next(e)
  })

  on('turn.step', async function* ($, e, next) {
    const creds = await readCreds($)
    const stream = next(e)
    if (!creds) {
      return yield* stream
    }
    const { session, socket, token } = creds
    const agent = e.agentId ?? ''
    const step = `${e.turnId}:${e.index}`
    let pieces: Piece[] = []
    let sent = 0
    const thinking = new Set<number>()
    // One send at a time, in order; one that fails is dropped.
    let queue: Promise<unknown> = Promise.resolve()
    const send = (end: boolean) => {
      const body = JSON.stringify({ session, token, agent, step, end, pieces })
      pieces = []
      sent = Date.now()
      queue = queue
        .then(() => $.http.fetch('http://mako/live', { method: 'POST', body, socketPath: socket }))
        .catch(() => undefined)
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
