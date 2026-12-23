import { spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { closeSync, constants, fstatSync, lstatSync, mkdirSync, openSync, readdirSync, readFileSync, readlinkSync, realpathSync, writeFileSync } from 'node:fs'
import { homedir } from 'node:os'
import { dirname, isAbsolute, join, relative, sep } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'

const binary = process.argv[2]
if (!binary || !isAbsolute(binary)) throw Error('Expected an absolute Lyon or Lyon Business executable path')
const options = process.argv.slice(3)
const flags = new Set()
while (['--allow-read', '--legacy-argv'].includes(options[0])) flags.add(options.shift())
const launch = options.join(' ')
if (options.some(arg => !arg || /\s/.test(arg)) || !['', '--version', 'agent', 'agent stdio', 'agent --always-approve stdio', 'acp', '--acp'].includes(launch)) {
  throw Error('Unsupported bridge argument')
}
if (launch === '--version') {
  console.log('lyon-acp 1.0.0')
  process.exit(0)
}
const modelState = { currentModelId: 'lyon-default', availableModels: [{ modelId: 'lyon-default', name: 'Lyon · CLI default' }] }
const workspace = realpathSync(process.cwd())
const stateDir = join(process.env.XDG_STATE_HOME || join(homedir(), '.local', 'state'), 'lyon-orca')
const backend = realpathSync(binary)
const statePath = id => {
  if (typeof id !== 'string' || !/^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/.test(id)) throw Error('Invalid session ID')
  if (!isAbsolute(stateDir)) throw Error('Expected absolute state directory')
  let parent = stateDir
  while (!lstatSync(parent, { throwIfNoEntry: false })) {
    if (dirname(parent) === parent) throw Error('Missing state volume')
    parent = dirname(parent)
  }
  const dir = join(realpathSync(parent), relative(parent, stateDir))
  const rel = relative(workspace, dir)
  if (!isAbsolute(rel) && rel !== '..' && !rel.startsWith('..' + sep)) throw Error('Session state must be outside the workspace')
  mkdirSync(dir, { recursive: true, mode: 0o700 })
  const metadata = lstatSync(dir)
  if (!metadata.isDirectory() || !isPrivate(metadata)) throw Error('Unsafe session directory')
  return join(dir, id + '.json')
}
const sessions = new Map()
const send = body => {
  if (!process.stdout.destroyed) process.stdout.write(JSON.stringify({ jsonrpc: '2.0', ...body }) + '\n')
}
let initialized = false
const windows = process.platform === 'win32'

function isPrivate(info) {
  return windows || (info.uid === process.getuid() && (info.mode & 0o077) === 0)
}

async function* boundedLines(stream, source) {
  let parts = [], size = 0
  for await (const chunk of stream) {
    let offset = 0
    while (offset < chunk.length) {
      const newline = chunk.indexOf(10, offset)
      const part = chunk.subarray(offset, newline < 0 ? chunk.length : newline)
      size += part.length
      if (size > 8 * 1024 * 1024) throw RangeError(`${source} line exceeds 8 MiB`)
      parts.push(part)
      if (newline < 0) break
      yield Buffer.concat(parts, size).toString('utf8')
      parts = []
      size = 0
      offset = newline + 1
    }
  }
  if (size) yield Buffer.concat(parts, size).toString('utf8')
}

function diagnostic(text, limit = 4096) {
  const clean = text
    .replace(/\b(?:authorization|proxy-authorization|cookie)\b["']?\s*[:=][^\r\n]*/gi, '[redacted]')
    .replace(/\b(?:bearer|basic)\s+[^\s,;]+/gi, '[redacted]')
    .replace(/(?:api[_-]?key|token|password|passwd|secret(?:[_-]?key)?|credential|\bkey)["']?\s*[:=]\s*(?:"[^"\n]*(?:"|$)|'[^'\n]*(?:'|$)|[^\s,;]+)/gi, '[redacted]')
    .replace(/\b(?:sk-|gh[pousr]_|github_pat_|xox[baprs]-)[\w.-]+/gi, '[redacted]')
    .replace(/(https?:\/\/)[^/\s@]+@/gi, '$1[redacted]@')
    .trim()
  const bytes = Buffer.alloc(limit)
  return bytes.toString('utf8', 0, bytes.write(clean))
}

function reason(event) {
  return [event.message, event.error?.message, event.error, event.reason, event.summary, event.output, event.text]
    .find(value => typeof value === 'string' && value.trim())
}

const GRACE_MS = 1500 // what the backend gets between SIGTERM and SIGKILL
const DRAIN_MS = 250 // what its pipes get once the backend has exited

function stop(child) {
  if (!child.pid || child.stopping) return
  child.stopping = true
  clearInterval(child.watch)
  if (windows) {
    if (child.exitCode !== null || child.signalCode !== null) return
    const kill = spawn(join(process.env.SystemRoot, 'System32', 'taskkill.exe'), ['/PID', String(child.pid), '/T', '/F'], { windowsHide: true, stdio: 'ignore', timeout: 5000 })
    kill.on('error', () => child.kill())
    kill.on('close', code => { if (code !== 0) child.kill() })
    return
  }
  // Asked first, so the backend runs its own handlers; then made sure of, down to the
  // processes that left its group or outlived it.
  const group = -child.pid
  const targets = tree(child)
  signal(group, 'SIGTERM')
  for (const pid of targets) signal(pid, 'SIGTERM')
  const deadline = Date.now() + GRACE_MS
  const timer = setInterval(() => {
    const left = [group, ...targets].filter(alive)
    if (left.length && Date.now() < deadline) return
    clearInterval(timer)
    for (const pid of left) signal(pid, 'SIGKILL')
  }, 50)
}

function alive(pid) {
  try { process.kill(pid, 0); return true }
  catch (err) { return err.code === 'EPERM' }
}

function signal(pid, name) {
  try { process.kill(pid, name) }
  // ESRCH: already gone. EPERM: nothing here that is ours to signal, which is
  // also what a group whose members have all exited says on macOS until they are
  // reaped (XNU's killpg1 walks past zombies and reports the empty walk as EPERM),
  // the state a backend is in while its last lines are read. Either way there is
  // nothing left to stop, and no error may replace the turn's own outcome.
  catch (err) { if (err.code !== 'ESRCH' && err.code !== 'EPERM') throw err }
}

// Every process below `pid` right now, whatever process group it is in.
function descendants(pid) {
  const parents = new Map()
  try {
    for (const name of readdirSync('/proc')) {
      if (!/^\d+$/.test(name)) continue
      try {
        const stat = readFileSync(`/proc/${name}/stat`, 'utf8')
        parents.set(Number(name), Number(stat.slice(stat.lastIndexOf(')') + 2).split(' ')[1]))
      } catch { /* gone meanwhile */ }
    }
  } catch { return new Set() } // no /proc: the process group is all there is
  const found = new Set()
  for (let grew = true; grew;) {
    grew = false
    for (const [child, parent] of parents) {
      if (child !== pid && !found.has(child) && (parent === pid || found.has(parent))) {
        found.add(child)
        grew = true
      }
    }
  }
  return found
}

function selfFds() {
  const fds = new Set()
  try {
    for (const fd of readdirSync('/proc/self/fd')) {
      try { fds.add(readlinkSync(`/proc/self/fd/${fd}`)) } catch { /* gone */ }
    }
  } catch { /* no /proc */ }
  return fds
}

function ancestors(pid) {
  const seen = new Set([pid])
  let cur = pid
  while (cur > 1) {
    try {
      const stat = readFileSync(`/proc/${cur}/stat`, 'utf8')
      const ppid = Number(stat.slice(stat.lastIndexOf(')') + 2).split(' ')[1])
      if (!(ppid > 0) || seen.has(ppid)) break
      seen.add(ppid)
      cur = ppid
    } catch { break }
  }
  return seen
}

function captureStdioSockets(child, ownFds) {
  try {
    for (const fd of ['0', '1', '2']) {
      try {
        const link = readlinkSync(`/proc/${child.pid}/fd/${fd}`)
        if (/^(?:socket|pipe):\[\d+\]$/.test(link) && !ownFds.has(link)) child.sockets.add(link)
      } catch { /* fd closed or gone */ }
    }
  } catch { /* no /proc, or gone already */ }
}

// Remembered while the backend runs, so a daemon that closed its pipes is still found;
// the backend's own ends of its stdio sockets are read at once, while it is certain to
// exist: whoever holds one is a descendant, whatever group or session it moved to.
function watch(child) {
  child.descendants = new Set()
  child.sockets = new Set()
  const ownFds = selfFds()
  captureStdioSockets(child, ownFds)
  if (windows) return
  child.watch = setInterval(() => {
    if (child.exitCode !== null || child.signalCode !== null) return clearInterval(child.watch)
    if (!child.sockets.size) captureStdioSockets(child, ownFds)
    child.descendants = descendants(child.pid)
  }, 250)
  child.watch.unref()
}

// What a stop has to reach: the descendants seen so far, and every process still
// holding one of the backend's stdio sockets, the ones able to outlive it unseen.
function tree(child) {
  const found = new Set(child.descendants)
  if (!child.sockets.size) return found
  const skip = ancestors(process.pid)
  skip.add(child.pid)
  try {
    for (const name of readdirSync('/proc')) {
      const pid = Number(name)
      if (!(pid > 0) || skip.has(pid)) continue
      try {
        for (const fd of readdirSync(`/proc/${name}/fd`)) {
          if (child.sockets.has(readlinkSync(`/proc/${name}/fd/${fd}`))) {
            found.add(pid)
            break
          }
        }
      } catch { /* not ours, or gone */ }
    }
  } catch { /* no /proc */ }
  return found
}

async function turn(session, { sessionId, prompt }) {
  if (session.child) throw Error('Turn already running')
  if (!Array.isArray(prompt) || prompt.some(block => block.type !== 'text' || typeof block.text !== 'string')) {
    throw Error('Only text prompts are supported')
  }
  let text = prompt.map(block => block.text).join('\n')
  if (!text.trim()) throw Error('Expected nonempty text')
  if (!session.resume && session.rules) text = `${session.rules}\n\n${text}`
  if (Buffer.byteLength(text) > 4194304) throw Error('Expected 1–4194304 bytes of text')
  const args = ['--output-format', 'stream-json']
  if (flags.has('--allow-read')) args.push('--allow-read')
  if (session.resume) args.push('--resume', session.resume)
  if (flags.has('--legacy-argv')) {
    if (Buffer.byteLength(text) > 12000 || text.includes('\0')) throw Error('Legacy CLI requires text up to 12000 bytes without NUL')
    args.push(`--prompt=${text}`)
  } else args.push('--prompt-stdin')
  const child = spawn(backend, args, { cwd: workspace, detached: !windows, windowsHide: true })
  const stderr = Buffer.alloc(4096)
  let used = 0
  child.stderr.on('data', chunk => { used += chunk.copy(stderr, used) })
  session.child = child
  session.cancelled = false
  watch(child)
  const closed = new Promise(resolve => {
    child.on('error', err => {
      used += stderr.write(err.message, used)
      resolve(-1)
    })
    child.on('close', resolve)
  })
  child.stdin.on('error', () => stop(child))
  child.stdin.end(flags.has('--legacy-argv') ? undefined : text)
  const update = data => send({ method: 'session/update', params: { sessionId, update: data } })
  const message = text => update({ sessionUpdate: 'agent_message_chunk', content: { type: 'text', text } })
  let result, streamed = false, runFailed = false, lastError = ''
  const anonymous = new Map()
  const pending = new Set()
  try {
    // Once the backend has exited, whatever still holds its pipes has nothing left to
    // say: the stream gets a moment to drain and is then given up on.
    const drained = new Promise(resolve => child.once('exit', resolve)).then(() => delay(DRAIN_MS))
    const lines = boundedLines(child.stdout, 'CLI')[Symbol.asyncIterator]()
    let reading = lines.next()
    for (;;) {
      const next = await Promise.race([reading, drained])
      if (next === undefined) {
        child.stdout.destroy()
        await reading.catch(() => {})
        break
      }
      if (next.done) break
      reading = lines.next()
      const line = next.value
      if (session.cancelled || !line.trim()) continue
      const event = JSON.parse(line)
      switch (event.type) {
        case 'delta':
          if (event.text) { streamed = true; message(event.text) }
          break
        case 'thinking': break
        case 'tasks_updated':
          update({
            sessionUpdate: 'plan',
            entries: (Array.isArray(event.tasks) ? event.tasks : []).filter(t => t && typeof t === 'object').map(t => ({
              content: String(t.text || t.content || ''),
              priority: ['high', 'medium', 'low'].includes(t.priority) ? t.priority : 'medium',
              status: t.status === 'cancelled' ? 'completed' :
                (['pending', 'in_progress', 'completed'].includes(t.status) ? t.status : 'pending')
            }))
          })
          break
        case 'tool_start': case 'tool_call': {
          if (event.call_id === '') throw Error('Invalid tool ID')
          const id = event.call_id ?? randomUUID()
          if (pending.has(id)) throw Error('Duplicate tool ID')
          if (event.call_id == null) {
            const queue = anonymous.get(event.name) ?? []
            queue.push(id)
            anonymous.set(event.name, queue)
          }
          pending.add(id)
          update({ sessionUpdate: 'tool_call', toolCallId: id, title: event.title || event.name, status: 'in_progress', kind: 'other' })
          break
        }
        case 'tool_end': case 'tool_result': {
          if (event.call_id === '') throw Error('Invalid tool ID')
          const queue = anonymous.get(event.name)
          const toolCallId = event.call_id ?? queue?.shift()
          if (!pending.delete(toolCallId)) throw Error('Unpaired tool result')
          if (queue?.length === 0) anonymous.delete(event.name)
          const failed = ['blocked', 'unknown', 'failed', 'error', 'denied'].includes(event.status) ||
            !(event.ok ?? ['completed', 'success', 'ok'].includes(event.status))
          const data = { sessionUpdate: 'tool_call_update', toolCallId, status: failed ? 'failed' : 'completed' }
          if (failed) {
            const text = diagnostic(reason(event) || event.status || 'Tool failed', 512)
            data.content = [{ type: 'content', content: { type: 'text', text } }]
            data._meta = { status: event.status }
          }
          update(data)
          break
        }
        case 'error': case 'run_end': {
          if (event.type === 'error' || (event.type === 'run_end' && event.ok === false)) runFailed = true
          const detail = reason(event)
          if (detail) lastError = diagnostic(detail)
          break
        }
        case 'result': result = event; break
      }
    }
    // The exit status comes from `close` normally, and from `exit` when something the
    // backend left behind keeps the pipes open; stopping that is the finally's job.
    const code = await Promise.race([closed, drained.then(() => child.exitCode)])
    if (session.cancelled) return { stopReason: 'cancelled' }
    if (lastError === 'model requested an unadvertised tool') throw Error('Lyon refused a tool unavailable in this session')
    const success = result?.ok === true || (flags.has('--legacy-argv') && result?.ok === undefined && typeof result?.text === 'string' && !result.stop_reason)
    if (runFailed || code !== 0 || !success || typeof result.session !== 'string' || !/^[\w-]+$/.test(result.session)) {
      const detail = lastError || (result && !success && diagnostic(reason(result) || ''))
      const cause = [detail, diagnostic(stderr.toString('utf8', 0, used))].filter(Boolean).join('; ')
      throw Error(`Lyon turn failed (exit ${code}): ${cause || 'check the configured profile and CLI version'}`)
    }
    if (pending.size) throw Error('CLI exited with unfinished tools')
    if (session.resume && result.session !== session.resume) throw Error('Lyon session changed unexpectedly')
    if (!session.resume) {
      writeFileSync(statePath(sessionId), JSON.stringify({ workspace, backend, resume: result.session }), { flag: 'wx', mode: 0o600 })
      session.resume = result.session
    }
    if (!streamed && result.text) message(result.text)
    return { stopReason: 'end_turn' }
  } finally {
    // An exited backend can still leave processes behind, so they are stopped either
    // way, and a `close` the survivors keep from firing is not awaited forever.
    stop(child)
    await new Promise(resolve => {
      const timer = setTimeout(resolve, GRACE_MS + DRAIN_MS)
      timer.unref()
      closed.then(() => { clearTimeout(timer); resolve() })
    })
    for (const stream of [child.stdout, child.stderr]) stream?.destroy()
    for (const toolCallId of pending) update({ sessionUpdate: 'tool_call_update', toolCallId, status: 'failed' })
    session.child = null
  }
}

async function handle(request) {
  if (!request || typeof request !== 'object' || Array.isArray(request)) return send({ id: null, error: { code: -32600, message: 'Invalid request' } })
  const { id, method, params = {} } = request
  if (method === 'session/cancel') {
    const s = sessions.get(params?.sessionId)
    if (s?.child) { s.cancelled = true; stop(s.child) }
    return
  }
  if (id == null) return
  try {
    let result
    if (method === 'initialize') {
      if (params.protocolVersion !== 1) throw Error('Expected ACP protocol version 1')
      initialized = true
      result = { protocolVersion: 1, agentInfo: { name: 'lyon', title: 'Lyon', version: '1.0.0' }, agentCapabilities: { loadSession: false, sessionCapabilities: { resume: {} } }, authMethods: [], _meta: { modelState } }
    } else if (!initialized) throw Error('Initialize first')
    else if (method === 'x.ai/models/list') result = modelState
    else if (method === 'session/set_model' && sessions.has(params.sessionId) && params.modelId === modelState.currentModelId) result = {}
    else if (method === 'session/new' || method === 'session/resume') {
      if (!isAbsolute(params.cwd) || realpathSync(params.cwd) !== workspace) throw Error('Workspace does not match the launch directory')
      if (params.mcpServers?.length) throw Error('External MCP configuration is unsupported')
      if (params.additionalDirectories?.length) throw Error('Additional directories are unsupported')
      if (method === 'session/new') {
        const sessionId = randomUUID()
        statePath(sessionId)
        sessions.set(sessionId, { rules: typeof params._meta?.rules === 'string' ? params._meta.rules : '' })
        result = { sessionId, models: modelState }
      } else {
        const file = statePath(params.sessionId)
        let fd
        try { fd = openSync(file, constants.O_RDONLY | (constants.O_NOFOLLOW ?? 0) | (constants.O_NONBLOCK ?? 0)) }
        catch (err) { throw err.code === 'ELOOP' ? Error('Unsafe session state') : err }
        let saved
        try {
          const info = fstatSync(fd)
          if (!info.isFile() || info.nlink !== 1 || info.size > 65536) throw Error('Unsafe session state')
          if (!windows && (info.uid !== process.getuid() || (info.mode & 0o7777) !== 0o600)) throw Error('Unsafe session state')
          if (!constants.O_NOFOLLOW) {
            const entry = lstatSync(file)
            if (!entry.isFile() || entry.dev !== info.dev || entry.ino !== info.ino) throw Error('Unsafe session state')
          }
          saved = JSON.parse(readFileSync(fd, 'utf8'))
        } finally { closeSync(fd) }
        if (saved.workspace !== workspace || saved.backend !== backend || typeof saved.resume !== 'string' || !/^[\w-]+$/.test(saved.resume)) throw Error('Session does not belong to this workspace and backend')
        if (sessions.get(params.sessionId)?.child) throw Error('Turn already running')
        sessions.set(params.sessionId, { resume: saved.resume })
        result = { models: modelState }
      }
    } else if (method === 'session/prompt' && sessions.has(params.sessionId)) {
      result = await turn(sessions.get(params.sessionId), params)
    } else return send({ id, error: { code: -32601, message: 'Unknown method or session' } })
    send({ id, result })
  } catch (error) {
    send({ id, error: { code: -32603, message: error instanceof SyntaxError ? 'Invalid CLI stream' : error.message } })
  }
}
let stopping = false
function shutdown() {
  stopping = true
  for (const session of sessions.values()) if (session.child) stop(session.child)
  process.stdin.destroy()
}
process.stdout.on('error', err => {
  if (err.code !== 'EPIPE') process.exitCode = 1
  shutdown()
})
process.on('SIGTERM', shutdown)
process.on('SIGINT', shutdown)
try {
  for await (const line of boundedLines(process.stdin, 'Request')) {
    try { void handle(JSON.parse(line)) }
    catch { send({ id: null, error: { code: -32700, message: 'Invalid JSON' } }) }
  }
} catch (err) {
  if (err instanceof RangeError) send({ id: null, error: { code: -32600, message: err.message } })
  if (!stopping || err.code !== 'ERR_STREAM_PREMATURE_CLOSE') process.exitCode = 1
} finally {
  shutdown()
}
