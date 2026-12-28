import { expect, mock, test } from 'claude-code/testing'

const TEST_ENV = {
  MAKO_SESSION: 'sess-1',
  MAKO_LIVE_SOCKET: '/tmp/live.sock',
  MAKO_LIVE_TOKEN: 'tok-1',
}

const END_INPUT = { reason: 'other', sessionId: 'sess-1', resume: false } as any

const START = { surface: 'terminal', isInteractive: true, cwd: '/work' } as const

const reply = (status: number, body?: unknown) =>
  ({ value: { status, ok: status < 300, headers: {}, text: body === undefined ? '' : JSON.stringify(body) } }) as any

// daemon stands in for mako's daemon and the engine beneath the mod: it
// answers the mod's polls with polls in turn, a number being a status and
// {} what it says once they are used up, and records all the mod posts.
function daemon(on: any, polls: (object | number)[]) {
  const posts: { path: string; body: any }[] = []
  const toasts: string[] = []
  const statuses: string[] = []
  let polled = 0
  on('session.start', () => ({ cwd: '/work' }))
  on('session.end', () => ({ sessionId: 'sess-1' }))
  on('turn.start', (_$: any, e: any) => ({ turnId: e.turnId }))
  on('turn.complete', () => ({ text: '' }))
  on('command.register', () => ({ value: undefined }))
  on('ui.toast', (_$: any, e: any) => (toasts.push(e.text), { value: undefined }))
  on('ui.status', (_$: any, e: any) => (statuses.push(e.text ?? ''), { value: undefined }))
  on('http.fetch', (_$: any, e: any) => {
    const path = String(e.url).replace('http://mako', '')
    posts.push({ path, body: JSON.parse(String(e.init?.body ?? '{}')) })
    if (path !== '/poll') {
      return reply(204)
    }
    const next = polls[polled++] ?? {}
    return typeof next === 'number' ? reply(next) : reply(200, next)
  })
  const to = (path: string) => posts.filter(p => p.path === path).map(p => p.body)
  return { toasts, statuses, to, replyTo: (id: number) => to('/reply').find(r => r.id === id) }
}

test('takes a message off the poll, submits it and acknowledges it', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const submitted: string[] = []
  on('prompt.submit', (_$, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  const mako = daemon(on, [
    {
      message: { last_id: 7, prompt: '[Mako message 7] build passed', summary: 'Mako message from worker' },
      child_status: '1 subagent working',
    },
  ])

  await $.session.start(START)
  await clock.advance(100)
  await clock.advance(60)

  expect(submitted).toEqual(['[Mako message 7] build passed'])
  expect(mako.to('/messages/ack').map(b => b.ack_through)).toEqual([7])
  expect(mako.toasts).toEqual(['Mako message from worker'])
  expect(mako.statuses).toEqual(['1 subagent working', ''])
  expect(mako.to('/poll').map(b => b.after_message)).toEqual([0, 7])
})

test('a message refused after an interrupt goes in at the end of the next turn, those behind it with it', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const submitted: string[] = []
  let refuseFirst = true
  on('prompt.submit', (_$, e) => {
    if (refuseFirst) {
      refuseFirst = false
      return { drop: 'the session was stopped and nobody has sent input since' }
    }
    submitted.push(e.text)
    return { text: e.text }
  })
  const mako = daemon(on, [
    { message: { last_id: 1, prompt: 'msg-1' } },
    { message: { last_id: 2, prompt: 'msg-2' } },
  ])
  const acked = () => mako.to('/messages/ack').map(b => b.ack_through)

  await $.session.start(START)
  await clock.advance(100)
  await clock.advance(60)
  expect(submitted).toEqual([])
  expect(acked()).toEqual([])

  await $.turn.complete({ turnId: 't1', answer: 'ok', durationMs: 10, isAborted: false, reason: 'answer' } as any)
  await clock.settle()
  expect(submitted).toEqual(['msg-1\n\nmsg-2'])
  expect(acked()).toEqual([2])
})

test('messages that come while one waits its turn go in as one prompt, up to a size', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const submitted: string[] = []
  const turns: (() => void)[] = []
  on('prompt.submit', async (_$, e) => {
    submitted.push(e.text)
    await new Promise<void>(resolve => turns.push(resolve))
    return { text: e.text }
  })
  const long = 'x'.repeat(64 << 10)
  const mako = daemon(on, [
    { message: { last_id: 1, prompt: 'msg-1', summary: 'one' } },
    { message: { last_id: 2, prompt: 'msg-2', summary: 'two' } },
    { message: { last_id: 4, prompt: 'msg-3\n\nmsg-4', summary: '2 Mako messages' } },
    { message: { last_id: 5, prompt: long, summary: 'long' } },
  ])
  const acked = () => mako.to('/messages/ack').map(b => b.ack_through)

  await $.session.start(START)
  await clock.advance(100)
  for (let i = 0; i < 4; i++) {
    await clock.advance(60)
  }
  expect(submitted).toEqual(['msg-1'])
  expect(acked()).toEqual([])

  turns[0]!()
  await clock.settle()
  expect(submitted.slice(1)).toEqual(['msg-2\n\nmsg-3\n\nmsg-4'])
  turns[1]!()
  await clock.settle()
  expect(submitted.slice(2)).toEqual([long])
  turns[2]!()
  await clock.settle()
  expect(acked()).toEqual([1, 4, 5])
  expect(mako.toasts).toEqual(['one', 'two, and more', 'long'])
})

test('/mako command returns display-only project status', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)

  on('session.start', () => ({ cwd: '/work' }))
  on('session.end', () => ({ sessionId: 'sess-1' }))
  on('command.register', () => ({ value: undefined }) as any)
  on('ui.status', () => ({ value: undefined }))
  on('http.fetch', (_$, e) => {
    if (String(e.url).endsWith('/mako/status')) {
      return {
        value: {
          status: 200,
          ok: true,
          headers: {},
          text: JSON.stringify({
            summary: 'Mako session sess-1 (/work) · 0 pending message(s)',
            child_status: '2 subagents working',
          }),
        },
      }
    }
    return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ has_messages: false }) } }
  })

  await $.session.start({ surface: 'terminal', isInteractive: true, cwd: '/work' })
  const ans = await $.command.run({ command: 'mako', args: '' } as any)
  await $.session.end(END_INPUT)
  await clock.settle()

  expect(ans.text).toBe('Mako session sess-1 (/work) · 0 pending message(s)')
  expect(ans.isTextDisplayOnly).toBe(true)
})

test('forwards prompt.suggest ghost text to daemon and clears on prompt.submit and turn.start', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)

  const suggestions: string[] = []
  let showNext = true

  on('session.start', () => ({ cwd: '/work' }))
  on('session.end', () => ({ sessionId: 'sess-1' }))
  on('command.register', () => ({ value: undefined }) as any)
  on('ui.status', () => ({ value: undefined }))
  on('prompt.suggest', () => ({ isShown: showNext }))
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  on('turn.start', (_$, e) => ({ turnId: e.turnId }))
  on('http.fetch', (_$, e) => {
    if (String(e.url).endsWith('/suggestion')) {
      const body = JSON.parse(String(e.init?.body ?? '{}'))
      suggestions.push(body.text)
      return { value: { status: 204, ok: true, headers: {}, text: '' } }
    }
    return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ has_messages: false }) } }
  })

  await $.session.start({ surface: 'terminal', isInteractive: true, cwd: '/work' })

  await $.prompt.suggest({ text: 'Run the unit tests' } as any)
  await clock.settle()
  expect(suggestions).toEqual(['Run the unit tests'])

  // Suppressed suggestion (isShown: false) is not forwarded.
  showNext = false
  await $.prompt.suggest({ text: 'Should not show' } as any)
  await clock.settle()
  expect(suggestions).toEqual(['Run the unit tests'])

  // Submitting a prompt or starting a turn clears ghost text.
  await $.prompt.submit({ text: 'Run the unit tests' } as any)
  await clock.settle()
  expect(suggestions).toEqual(['Run the unit tests', ''])

  showNext = true
  await $.prompt.suggest({ text: 'Commit the changes' } as any)
  await clock.settle()
  await $.turn.start({ turnId: 't2' } as any)
  await clock.settle()
  expect(suggestions).toEqual(['Run the unit tests', '', 'Commit the changes', ''])

  await $.session.end(END_INPUT)
})

test('sends suggestion updates in order and skips repeats', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)

  const arrived: string[] = []
  let release: () => void = () => {}
  const slow = new Promise<void>(resolve => {
    release = resolve
  })

  on('session.start', () => ({ cwd: '/work' }))
  on('session.end', () => ({ sessionId: 'sess-1' }))
  on('command.register', () => ({ value: undefined }) as any)
  on('ui.status', () => ({ value: undefined }))
  on('prompt.suggest', () => ({ isShown: true }))
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  on('turn.start', (_$, e) => ({ turnId: e.turnId }))
  on('http.fetch', async (_$, e) => {
    if (String(e.url).endsWith('/suggestion')) {
      const body = JSON.parse(String(e.init?.body ?? '{}'))
      if (body.text) {
        await slow
      }
      arrived.push(body.text)
      return { value: { status: 204, ok: true, headers: {}, text: '' } }
    }
    return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ has_messages: false }) } }
  })

  await $.session.start({ surface: 'terminal', isInteractive: true, cwd: '/work' })

  // The clear waits behind the slow suggestion instead of overtaking it.
  await $.prompt.suggest({ text: 'Run the unit tests' } as any)
  await $.prompt.submit({ text: 'Run the unit tests' } as any)
  await clock.settle()
  expect(arrived).toEqual([])
  release()
  await clock.settle()
  expect(arrived).toEqual(['Run the unit tests', ''])

  // A clear with nothing shown, and the same suggestion twice, send nothing new.
  await $.turn.start({ turnId: 't2' } as any)
  await $.prompt.suggest({ text: 'Commit the changes' } as any)
  await $.prompt.suggest({ text: 'Commit the changes' } as any)
  await clock.settle()
  expect(arrived).toEqual(['Run the unit tests', '', 'Commit the changes'])

  await $.session.end(END_INPUT)
})

test('a subagent turn keeps the suggestion, and one offered before a newer turn is not sent', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)

  const arrived: string[] = []
  let offer: () => void = () => {}
  const offered = new Promise<void>(resolve => {
    offer = resolve
  })
  let gate = false

  on('session.start', () => ({ cwd: '/work' }))
  on('session.end', () => ({ sessionId: 'sess-1' }))
  on('command.register', () => ({ value: undefined }) as any)
  on('ui.status', () => ({ value: undefined }))
  on('prompt.suggest', async () => {
    if (gate) {
      await offered
    }
    return { isShown: true }
  })
  on('turn.start', (_$, e) => ({ turnId: e.turnId }))
  on('http.fetch', (_$, e) => {
    if (String(e.url).endsWith('/suggestion')) {
      arrived.push(JSON.parse(String(e.init?.body ?? '{}')).text)
      return { value: { status: 204, ok: true, headers: {}, text: '' } }
    }
    return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ has_messages: false }) } }
  })

  await $.session.start({ surface: 'terminal', isInteractive: true, cwd: '/work' })

  await $.prompt.suggest({ text: 'Run the unit tests' } as any)
  await $.turn.start({ turnId: 'sub-1', agentId: 'agent-1' } as any)
  await clock.settle()
  expect(arrived).toEqual(['Run the unit tests'])

  // The suggestion settles only after the main turn started: it is stale.
  gate = true
  const pending = $.prompt.suggest({ text: 'Commit the changes' } as any)
  await $.turn.start({ turnId: 't2' } as any)
  offer()
  await pending
  await clock.settle()
  expect(arrived).toEqual(['Run the unit tests', ''])

  await $.session.end(END_INPUT)
})

test('a suggestion update the daemon refused goes out again', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)

  const sent: string[] = []
  let refuse = true

  on('session.start', () => ({ cwd: '/work' }))
  on('session.end', () => ({ sessionId: 'sess-1' }))
  on('command.register', () => ({ value: undefined }) as any)
  on('ui.status', () => ({ value: undefined }))
  on('prompt.suggest', () => ({ isShown: true }))
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  on('turn.start', (_$, e) => ({ turnId: e.turnId }))
  on('http.fetch', (_$, e) => {
    if (String(e.url).endsWith('/suggestion')) {
      sent.push(JSON.parse(String(e.init?.body ?? '{}')).text)
      if (refuse) {
        return { value: { status: 503, ok: false, headers: {}, text: '' } }
      }
      return { value: { status: 204, ok: true, headers: {}, text: '' } }
    }
    return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ has_messages: false }) } }
  })

  await $.session.start({ surface: 'terminal', isInteractive: true, cwd: '/work' })

  await $.prompt.suggest({ text: 'Run the unit tests' } as any)
  await clock.settle()
  // The refused suggestion is not taken as delivered: the same one again is sent.
  refuse = false
  await $.prompt.suggest({ text: 'Run the unit tests' } as any)
  await clock.settle()
  expect(sent).toEqual(['Run the unit tests', 'Run the unit tests'])

  // A delivered one is not sent twice.
  await $.prompt.suggest({ text: 'Run the unit tests' } as any)
  await clock.settle()
  expect(sent).toEqual(['Run the unit tests', 'Run the unit tests'])

  await $.session.end(END_INPUT)
})

test('reads session live token from live-tokens/<sha256[:16]> when MAKO_LIVE_TOKEN is unset', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, {
    MAKO_SESSION: 'sess-1',
    MAKO_LIVE_SOCKET: '/var/run/mako/live.sock',
  })

  const readPaths: string[] = []
  on('fs.read', (_$, e) => {
    readPaths.push(String(e.path))
    return { value: 'file-secret-tok\n' }
  })
  const mako = daemon(on, [])

  await $.session.start(START)
  await clock.advance(100)

  expect(readPaths).toEqual(['/var/run/mako/live-tokens/abe633f3a47a2758174eabe9160daf36'])
  expect(mako.to('/poll').map(b => b.token)).toEqual(['file-secret-tok'])
})

test('answers a side question with a fork of the conversation, polling on meanwhile', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const mako = daemon(on, [{ requests: [{ id: 3, kind: 'fork', prompt: 'which file?' }] }])
  let answer: (r: any) => void = () => undefined
  const forked: string[] = []
  on('model.fork', async (_$, e) => {
    forked.push(e.prompt)
    return { value: await new Promise(resolve => (answer = resolve)) } as any
  })

  await $.session.start(START)
  await clock.advance(100)
  await clock.advance(60)
  await clock.advance(60)
  expect(mako.to('/poll').map(b => b.after_request)).toEqual([0, 3, 3])
  expect(mako.to('/reply')).toEqual([])

  answer({ isAnswered: true, text: 'retry.go owns it.', usage: {} })
  await clock.settle()
  expect(forked).toEqual(['which file?'])
  expect(mako.to('/reply')).toEqual([{ session: 'sess-1', token: 'tok-1', id: 3, text: 'retry.go owns it.' }])
})

test('a fork with no reply is asked once more, and its reason posted when it has none', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const mako = daemon(on, [
    {
      requests: [
        { id: 1, kind: 'fork', prompt: 'first' },
        { id: 2, kind: 'fork', prompt: 'second' },
        { id: 3, kind: 'fork', prompt: 'third' },
      ],
    },
  ])
  const forked: string[] = []
  on('model.fork', (_$, e) => {
    forked.push(e.prompt)
    if (e.prompt === 'first') {
      // Nothing the first time, a reply the second.
      const again = forked.filter(p => p === 'first').length > 1
      return { value: again ? { isAnswered: true, text: 'now it answers', usage: {} } : { isAnswered: false, reason: 'empty-reply', usage: {} } } as any
    }
    if (e.prompt === 'second') {
      return { value: { isAnswered: false, reason: 'nothing-to-fork' } } as any
    }
    throw new Error('fork broke')
  })

  await $.session.start(START)
  await clock.advance(100)
  await clock.settle()

  expect([...forked].sort()).toEqual(['first', 'first', 'second', 'third'])
  expect(mako.replyTo(1).text).toBe('now it answers')
  expect(mako.replyTo(2).reason).toBe('nothing-to-fork')
  expect(mako.replyTo(2).text).toBe(undefined)
  expect(typeof mako.replyTo(3).reason).toBe('string')
})

test('polls on past a daemon starting again and /clear, and stops when the session is unknown', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const mako = daemon(on, [503, {}, 404])

  await $.session.start(START)
  await clock.advance(100)
  expect(mako.to('/poll').length).toBe(1)
  await clock.advance(2000)
  expect(mako.to('/poll').length).toBe(2)
  // /clear ends the session and starts none.
  await $.session.end({ ...END_INPUT, reason: 'clear' })
  await clock.advance(60)
  expect(mako.to('/poll').length).toBe(3)
  await clock.advance(60_000)
  expect(mako.to('/poll').length).toBe(3)
})

test('a session started again under the same mod keeps its one poll and its place', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  on('prompt.submit', (_$, e) => ({ text: e.text }))
  const mako = daemon(on, [{ message: { last_id: 4, prompt: 'once' } }])

  await $.session.start(START)
  await clock.advance(100)
  await $.session.start(START)
  await clock.advance(60)
  await clock.advance(60)
  expect(mako.to('/poll').map(b => b.after_message)).toEqual([0, 4, 4])
})

test('sets the model by its /config row, and says why when it is refused', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const mako = daemon(on, [
    {
      requests: [
        { id: 1, kind: 'set', setting: 'model', value: 'opus' },
        { id: 2, kind: 'set', setting: 'model', value: 'claude-not-in-the-menu' },
        { id: 3, kind: 'set', setting: 'model', value: 'fable' },
      ],
    },
  ])
  on('session.model', () => ({ value: 'claude-opus-5-6' }) as any)
  on('config.set', (_$, e) => {
    switch (e.value) {
      case 'opus':
        return { value: 'opus' }
      case 'fable':
        return { deny: 'set by your organization' }
      default:
        return { deny: 'takes one of: opus, sonnet' }
    }
  })

  await $.session.start(START)
  await clock.advance(100)
  await clock.settle()
  expect(mako.replyTo(1).text).toBe('claude-opus-5-6')
  expect(mako.replyTo(2).type).toBe(true)
  expect(mako.replyTo(3).reason).toBe('set by your organization')
  expect(mako.replyTo(3).type).toBe(undefined)
})

for (const { status, draft, want } of [
  { status: 'idle', draft: 'half a thought', want: { ran: true } },
  { status: 'busy', draft: '', want: { type: true } },
  { status: 'busy', draft: 'half a thought', want: { refused: true } },
  { status: 'waiting', draft: '', want: { refused: true } },
] as { status: string; draft: string; want: { ran?: boolean; type?: boolean; refused?: boolean } }[]) {
  test(`sets the effort while ${status}${draft ? ' with a draft' : ''}: ${Object.keys(want)[0]}`, async ($, on) => {
    const clock = mock.clock(on)
    mock.env(on, TEST_ENV)
    const mako = daemon(on, [{ requests: [{ id: 1, kind: 'set', setting: 'effort', value: 'high' }] }])
    const ran: string[] = []
    on('session.info', () => ({ value: { state: { status } } }) as any)
    on('prompt.read', () => ({ value: { text: draft } }) as any)
    on('command.run', (_$, e) => {
      ran.push(`${e.command} ${e.args}`)
      return { text: '' }
    })

    await $.session.start(START)
    await clock.advance(100)
    await clock.settle()
    expect(ran).toEqual(want.ran ? ['effort high'] : [])
    expect(mako.replyTo(1).type).toBe(want.type)
    expect(!!mako.replyTo(1).reason).toBe(!!want.refused)
  })
}

test('tells of the permission mode it finds, again with each poll', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  on('state.get', (_$, e) => ({ value: { value: e.key === 'mode' ? 'plan' : undefined, version: 1 } }) as any)
  const mako = daemon(on, [])

  await $.session.start(START)
  await clock.advance(100)
  await clock.advance(60)
  const [told] = mako.to('/state')
  expect(told.mode).toBe('plan')
  expect(mako.to('/poll').map(b => [b.mode, b.mode_at])).toEqual([
    ['plan', told.mode_at],
    ['plan', told.mode_at],
  ])
})

test('a mod loaded again takes a message its last load handed over as delivered', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  on('state.get', (_$, e) => ({ value: { value: e.key === 'handedOver' ? 7 : undefined, version: 1 } }) as any)
  const mako = daemon(on, [{ message: { last_id: 7, prompt: 'again' } }])
  const submitted: string[] = []
  on('prompt.submit', (_$, e) => (submitted.push(e.text), { text: e.text }))

  await $.session.start(START)
  await clock.advance(100)
  await clock.settle()
  expect(mako.to('/messages/ack').map(b => b.ack_through)).toEqual([7])
  expect(mako.to('/poll')[0].after_message).toBe(7)
  expect(submitted).toEqual([])
})

test('lists the slash commands on request', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const mako = daemon(on, [{ requests: [{ id: 1, kind: 'commands' }] }])
  on('command.list', () => ({ value: [{ name: 'deploy', description: 'Ship it', source: 'plugin', plugin: 'ops' }] }) as any)

  await $.session.start(START)
  await clock.advance(100)
  await clock.settle()
  expect(mako.replyTo(1).commands).toEqual([{ name: 'deploy', description: 'Ship it', source: 'plugin', plugin: 'ops' }])
})

test('tells of the main turns in order, and again with the next poll', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)
  const mako = daemon(on, [])

  await $.session.start(START)
  await $.turn.start({ turnId: 't1', text: 'go' } as any)
  await $.turn.start({ turnId: 's1', text: 'sub', agentId: 'a1' } as any)
  await $.turn.complete({ turnId: 's1', answer: '', durationMs: 1, reason: 'answer', agentId: 'a1' } as any)
  await $.turn.complete({ turnId: 't1', answer: '', durationMs: 1, reason: 'aborted' } as any)
  await $.turn.start({ turnId: 't2', text: 'queued' } as any)
  await clock.settle()
  const told = mako.to('/state')
  expect(told.map(b => b.turn)).toEqual(['running', 'aborted', 'running'])
  expect(told[0].turn_at < told[1].turn_at && told[1].turn_at < told[2].turn_at).toBe(true)

  await clock.advance(100)
  const poll = mako.to('/poll')[0]
  expect([poll.turn, poll.turn_at]).toEqual(['running', told[2].turn_at])
})

test('holds a mid-turn prompt for the next turn when the daemon says to queue it', async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, TEST_ENV)

  const entered: string[] = []
  const asked: boolean[] = []
  let queue = true
  let box = ''

  on('session.start', () => ({ cwd: '/work' }))
  on('session.end', () => ({ sessionId: 'sess-1' }))
  on('command.register', () => ({ value: undefined }) as any)
  on('ui.status', () => ({ value: undefined }))
  on('prompt.read', () => ({ value: { text: box, cursor: box.length } }) as any)
  on('prompt.fill', (_$, e) => {
    box = e.mode === 'replace' ? e.text : box + e.text
    return { isFilled: true } as any
  })
  on('prompt.submit', (_$, e) => {
    entered.push(e.text)
    return { text: e.text }
  })
  on('http.fetch', (_$, e) => {
    if (String(e.url).endsWith('/follow-up')) {
      asked.push(JSON.parse(String(e.init?.body ?? '{}')).other)
      return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ queue }) } }
    }
    return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ has_messages: false }) } }
  })

  await $.session.start({ surface: 'terminal', isInteractive: true, cwd: '/work' })
  const typed = { origin: { kind: 'composer' }, wait: false }

  // Idle: nothing to ask.
  await $.prompt.submit({ ...typed, text: 'first' } as any)
  expect(asked).toEqual([])

  const held = await $.prompt.submit({ ...typed, text: 'later', turnId: 't1' } as any)
  expect(held.drop).toBeDefined()
  expect(entered).toEqual(['first'])
  box = 'later and more'
  await clock.advance(50)
  await clock.settle()
  expect(entered).toEqual(['first', 'later'])
  expect(box).toEqual(' and more')

  queue = false
  await $.prompt.submit({ ...typed, text: 'now', turnId: 't1', wait: true } as any)
  expect(entered).toEqual(['first', 'later', 'now'])
  expect(asked).toEqual([false, true])

  await $.session.end(END_INPUT)
})
