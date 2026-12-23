import assert from 'node:assert/strict'
import { spawn, spawnSync } from 'node:child_process'
import { mkdtempSync, mkdirSync, rmSync, writeFileSync, readFileSync, existsSync, linkSync, chmodSync, statSync, symlinkSync, renameSync, copyFileSync } from 'node:fs'
import { setTimeout as delay } from 'node:timers/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

const bridge = fileURLToPath(new URL('lyon-acp.mjs', import.meta.url))

function cleanupBridge(t, child, root) {
  const closed = new Promise(resolve => child.once('close', resolve))
  t.after(async () => {
    child.stdin.end()
    const timer = setTimeout(() => child.kill(), 3000)
    const code = await closed
    clearTimeout(timer)
    rmSync(root, { recursive: true, force: true, maxRetries: 5 })
    assert.equal(code, 0)
  })
}

test('invalid prompts, overrides and foreign state cannot start a turn', { timeout: 10000 }, async t => {
  const root = mkdtempSync(join(tmpdir(), 'lyon-acp-'))
  const cwd = join(root, 'work')
  mkdirSync(cwd)
  const child = spawn(process.execPath, [bridge, process.execPath, 'agent', '--always-approve', 'stdio'], {
    cwd, env: { ...process.env, XDG_STATE_HOME: root }
  })
  cleanupBridge(t, child, root)
  const replies = createInterface({ input: child.stdout })[Symbol.asyncIterator]()
  let id = 0
  async function rpc(method, params) {
    child.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: ++id, method, params }) + '\n')
    const msg = JSON.parse((await replies.next()).value)
    assert.equal(msg.id, id)
    return msg
  }
  assert.match((await rpc('session/new', { cwd })).error.message, /Initialize/)
  await rpc('initialize', { protocolVersion: 1 })
  assert.match((await rpc('session/new', { cwd: root })).error.message, /Workspace/)
  assert.match((await rpc('session/new', { cwd, mcpServers: [{}] })).error.message, /MCP/)
  assert.match((await rpc('session/resume', { cwd, sessionId: '../outside' })).error.message, /Invalid session/)
  const { sessionId } = (await rpc('session/new', { cwd, _meta: { rules: 'instructions' } })).result
  for (const block of [{ type: 'image' }, { type: 'text', text: ' ' }, { type: 'text', text: '界'.repeat(1400000) }]) {
    const reply = await rpc('session/prompt', { sessionId, prompt: [block] })
    assert.match(reply.error.message, /text/)
  }
  assert.ok((await rpc('session/set_model', { sessionId, modelId: 'foreign' })).error)
  const target = join(root, 'saved')
  writeFileSync(target, '{}', { mode: 0o600 })
  linkSync(target, join(root, 'lyon-orca', sessionId + '.json'))
  assert.match((await rpc('session/resume', { cwd, sessionId })).error.message, /Unsafe session state/)
})

test('cancel stops the process group and malformed streams close pending tools', {
  skip: process.platform === 'win32', timeout: 10000
}, async t => {
  const root = mkdtempSync(join(tmpdir(), 'lyon-tree-'))
  const cwd = join(root, 'work')
  mkdirSync(cwd)
  const cli = join(root, 'cli')
  writeFileSync(cli, `#!/bin/sh
input=$(cat)
echo '{"type":"tool_start","call_id":"t","name":"read_file"}'
if [ "$input" = bad ]; then echo 'invalid'; exit 1; fi
(sleep 0.6; touch escaped) &
echo '{"type":"delta","text":"running"}'
wait
`, { mode: 0o700 })
  const child = spawn(process.execPath, [bridge, cli], { cwd, env: { ...process.env, XDG_STATE_HOME: root } })
  cleanupBridge(t, child, root)
  const replies = createInterface({ input: child.stdout })[Symbol.asyncIterator]()
  const next = async () => JSON.parse((await replies.next()).value)
  const send = (id, method, params) => child.stdin.write(JSON.stringify({ jsonrpc: '2.0', id, method, params }) + '\n')
  send(1, 'initialize', { protocolVersion: 1 })
  await next()
  send(2, 'session/new', { cwd })
  const { sessionId } = (await next()).result
  for (const text of ['bad', 'run']) {
    send(3, 'session/prompt', { sessionId, prompt: [{ type: 'text', text }] })
    assert.equal((await next()).params.update.status, 'in_progress')
    if (text === 'run') {
      assert.equal((await next()).params.update.content.text, 'running')
      send(undefined, 'session/cancel', { sessionId })
    }
    assert.equal((await next()).params.update.status, 'failed')
    const reply = await next()
    if (text === 'run') assert.equal(reply.result.stopReason, 'cancelled')
    else assert.equal(reply.error.message, 'Invalid CLI stream')
  }
  await delay(800)
  assert.equal(existsSync(join(cwd, 'escaped')), false)
})

const unix = { skip: process.platform === 'win32', timeout: 15000 }

function fixture(t, script) {
  const root = mkdtempSync(join(tmpdir(), 'orca-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const cli = join(root, 'cli')
  writeFileSync(cli, '#!/bin/sh\n' + script, { mode: 0o700 })
  const cwd = join(root, 'work')
  mkdirSync(cwd)
  async function start(args = [], dir = cwd, binary = cli, preload) {
    const child = spawn(process.execPath, [...(preload ? ['--import', preload] : []), bridge, binary, ...args], {
      cwd: dir, env: { ...process.env, XDG_STATE_HOME: root }
    })
    let stderr = ''
    child.stderr.on('data', buf => { stderr += buf })
    const closed = new Promise(resolve => child.once('close', resolve))
    t.after(async () => {
      child.stdin.end()
      const timer = setTimeout(() => child.kill(), 2000)
      const code = await closed
      clearTimeout(timer)
      assert.equal(code, 0, stderr)
    })
    const replies = createInterface({ input: child.stdout })[Symbol.asyncIterator]()
    const next = async () => JSON.parse((await replies.next()).value)
    let id = 0
    function send(method, params) {
      child.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: ++id, method, params }) + '\n')
    }
    async function rpc(method, params) {
      send(method, params)
      const updates = []
      for (;;) {
        const msg = await next()
        if (msg.method === 'session/update') updates.push(msg.params.update)
        else {
          assert.equal(msg.id, id)
          return { ...msg, updates }
        }
      }
    }
    assert.equal((await rpc('initialize', { protocolVersion: 1 })).result.protocolVersion, 1)
    const prompt = (sessionId, text) => rpc('session/prompt', { sessionId, prompt: [{ type: 'text', text }] })
    const open = async () => (await rpc('session/new', { cwd: dir })).result.sessionId
    const resume = sessionId => rpc('session/resume', { cwd: dir, sessionId })
    return { child, closed, next, send, rpc, prompt, open, resume }
  }
  return { root, cwd, cli, start }
}

test('stdin rejects a request over 8 MiB before newline or EOF', { timeout: 10000 }, async t => {
  const child = spawn(process.execPath, [bridge, process.execPath])
  t.after(() => child.kill())
  const closed = new Promise(resolve => child.once('close', resolve))
  const replies = createInterface({ input: child.stdout })[Symbol.asyncIterator]()
  const limit = 8 * 1024 * 1024
  const init = '{"id":1,"method":"initialize","params":{"protocolVersion":1}}'
  child.stdin.write(init.padEnd(limit) + '\n')
  assert.equal(JSON.parse((await replies.next()).value).result.protocolVersion, 1)
  child.stdin.write(Buffer.alloc(limit + 1, 32))
  assert.deepEqual(JSON.parse((await replies.next()).value), {
    jsonrpc: '2.0', id: null, error: { code: -32600, message: 'Request line exceeds 8 MiB' }
  })
  assert.equal(await closed, 1)
})

test('Rust null subagent IDs and Go tool results preserve pairing and failure details', unix, async t => {
  const { start } = fixture(t, `
case "$(cat)" in
rust) cat <<'EOF'
{"type":"thinking","text":"private"}
{"type":"tool_start","call_id":null,"name":"subagent"}
{"type":"tool_start","call_id":null,"name":"subagent"}
{"type":"tool_start","call_id":null,"name":"read"}
{"type":"tool_end","call_id":null,"name":"read","ok":true}
{"type":"tool_end","call_id":null,"name":"subagent","ok":false,"status":"blocked","summary":"permission denied Bearer secret123 ${'界'.repeat(300)}","output":"fallback"}
{"type":"tool_end","call_id":null,"name":"subagent","ok":true}
EOF
;;
go) cat <<'EOF'
{"type":"session.started","session":"saved"}
{"type":"tool_call","call_id":"g","name":"read"}
{"type":"tool_result","call_id":"g","status":"unknown","error":{"message":"timeout token=hidden"}}
EOF
;;
duplicate) echo '{"type":"tool_start","call_id":"a"}'; echo '{"type":"tool_call","call_id":"a"}';;
empty) echo '{"type":"tool_start","call_id":""}'; echo '{"type":"tool_end","call_id":"","ok":true}';;
unpaired) echo '{"type":"tool_result","name":"read"}';;
esac
echo '{"type":"result","session":"saved","ok":true,"text":"done"}'`)
  const client = await start()
  const id = await client.open()
  for (const name of ['rust', 'go']) {
    const { result, error, updates } = await client.prompt(id, name)
    assert.ifError(error)
    assert.equal(result.stopReason, 'end_turn')
    const calls = updates.filter(u => u.sessionUpdate === 'tool_call').map(u => u.toolCallId)
    const ends = updates.filter(u => u.sessionUpdate === 'tool_call_update')
    assert.equal(new Set(calls).size, name === 'rust' ? 3 : 1)
    assert.ok(calls.every(Boolean))
    assert.deepEqual(ends.map(u => u.toolCallId), name === 'rust' ? [calls[2], calls[0], calls[1]] : ['g'])
    assert.deepEqual(ends.map(u => u.status), name === 'rust' ? ['completed', 'failed', 'completed'] : ['failed'])
    const failed = ends.find(u => u.status === 'failed')
    assert.equal(failed._meta.status, name === 'rust' ? 'blocked' : 'unknown')
    const [block] = failed.content
    assert.equal(block.type, 'content')
    assert.equal(block.content.type, 'text')
    assert.match(block.content.text, name === 'rust' ? /permission denied/ : /timeout/)
    assert.doesNotMatch(block.content.text, /secret123|hidden|�/)
    assert.ok(Buffer.byteLength(block.content.text) <= 512)
    if (name === 'rust') assert.match(block.content.text, /界$/)
  }
  assert.match((await client.prompt(id, 'duplicate')).error.message, /duplicate/i)
  const empty = await client.prompt(id, 'empty')
  assert.match(empty.error.message, /invalid tool ID/i)
  assert.deepEqual(empty.updates, [])
  assert.match((await client.prompt(id, 'unpaired')).error.message, /unpaired/i)
})


test('resume across turns checks workspace, backend and private state', unix, async t => {
  const { start, root, cli } = fixture(t, `
if [ "$(cat)" = first ]; then [ "$#" = 3 ] || exit 1
else [ "$3:$4" = --resume:saved ] || exit 2; fi
echo '{"type":"result","session":"saved","ok":true}'`)
  const first = await start()
  const id = await first.open()
  assert.equal((await first.prompt(id, 'first')).result.stopReason, 'end_turn')
  const dir = join(root, 'lyon-orca')
  const file = join(dir, id + '.json')
  assert.equal(statSync(dir).mode & 0o777, 0o700)
  assert.equal(statSync(file).mode & 0o777, 0o600)
  first.child.stdin.end()
  await first.closed
  const client = await start()
  assert.ok((await client.resume(id)).result)
  for (const text of ['second', 'third']) assert.equal((await client.prompt(id, text)).result.stopReason, 'end_turn')
  const other = join(root, 'other')
  mkdirSync(other)
  const binary = join(root, 'other-cli')
  copyFileSync(cli, binary)
  for (const foreign of [await start([], other), await start([], undefined, binary)]) {
    assert.match((await foreign.resume(id)).error.message, /workspace and backend/)
  }
  chmodSync(dir, 0o755)
  assert.match((await client.resume(id)).error.message, /Unsafe session directory/)
  assert.equal(statSync(dir).mode & 0o777, 0o755)
  chmodSync(dir, 0o700)
  for (const mode of [0o644, 0o400]) {
    chmodSync(file, mode)
    assert.match((await client.resume(id)).error.message, /Unsafe session state/)
  }
  chmodSync(file, 0o600)
  renameSync(file, file + '.real')
  symlinkSync(file + '.real', file)
  assert.match((await client.resume(id)).error.message, /Unsafe session state/)
})

test('legacy argv pairs concurrent calls and limits UTF-8 prompts without NUL', unix, async t => {
  const { start } = fixture(t, `
[ "$3" = "--prompt=${'界'.repeat(4000)}" ] || exit 1
cat <<'EOF'
{"type":"tool_call","name":"read"}
{"type":"tool_call","name":"read"}
{"type":"tool_result","name":"read","ok":true}
{"type":"tool_result","name":"read","ok":true}
{"type":"result","session":"old","text":"ok"}
EOF`)
  const client = await start(['--legacy-argv', 'agent', 'stdio'])
  const id = await client.open()
  const { result, updates } = await client.prompt(id, '界'.repeat(4000))
  assert.equal(result.stopReason, 'end_turn')
  const [a, b, c, d] = updates.map(u => u.toolCallId)
  assert.notEqual(a, b)
  assert.deepEqual([c, d], [a, b])
  for (const text of ['界'.repeat(4000) + 'a', 'a\0b']) assert.match((await client.prompt(id, text)).error.message, /12000 bytes without NUL/)
})

test('error followed by a successful result still fails the turn', unix, async t => {
  const { start } = fixture(t, `
cat >/dev/null
echo '{"type":"error","message":"profile rejected"}'
echo '{"type":"result","ok":true,"session":"s"}'`)
  const client = await start()
  const { error } = await client.prompt(await client.open(), 'run')
  assert.match(error.message, /profile rejected/)
})

test('tasks_updated forwards normalized ACP plans and clears missing or invalid task lists', unix, async t => {
  const { start } = fixture(t, `
case "$(cat)" in
mixed) echo '{"type":"tasks_updated","tasks":[{"text":"Ship it","priority":"high","status":"in_progress"},{"text":"","content":"Fallback","priority":"low","status":"completed"},{"text":"Cancelled","priority":"urgent","status":"cancelled"},{"text":"Stale","status":"unknown"},{"priority":"high"},{"text":7,"status":"completed"}]}';;
null-entry) echo '{"type":"tasks_updated","tasks":[null]}';;
primitives) echo '{"type":"tasks_updated","tasks":[false,7,"x"]}';;
object) echo '{"type":"tasks_updated","tasks":{"text":"x"}}';;
missing) echo '{"type":"tasks_updated"}';;
esac
echo '{"type":"result","session":"saved","ok":true}'`)
  const client = await start()
  const id = await client.open()
  const { result, updates } = await client.prompt(id, 'mixed')
  assert.equal(result.stopReason, 'end_turn')
  assert.deepEqual(updates, [{
    sessionUpdate: 'plan',
    entries: [
      { content: 'Ship it', priority: 'high', status: 'in_progress' },
      { content: 'Fallback', priority: 'low', status: 'completed' },
      { content: 'Cancelled', priority: 'medium', status: 'completed' },
      { content: 'Stale', priority: 'medium', status: 'pending' },
      { content: '', priority: 'high', status: 'pending' },
      { content: '7', priority: 'medium', status: 'completed' }
    ]
  }])
  for (const text of ['null-entry', 'primitives', 'object', 'missing']) {
    assert.deepEqual((await client.prompt(id, text)).updates, [{ sessionUpdate: 'plan', entries: [] }])
  }
})

test('run_end failure, bounded redacted diagnostics and oversized CLI lines', unix, async t => {
  const { start } = fixture(t, `
case "$(cat)" in
end) echo '{"type":"result","ok":true,"session":"s"}'
     echo '{"type":"run_end","ok":false,"message":"denied api_key=secret123"}';;
error) echo '{"type":"error","message":"old"}'
       echo '{"type":"error","error":{"message":"bad profile password=secret123"}}'; exit 1;;
stderr) echo 'startup failed Authorization: Bearer secret123' >&2
        head -c 65536 /dev/zero | tr '\\000' x >&2; echo tail_marker >&2; exit 2;;
limit) head -c 8388608 /dev/zero | tr '\\000' ' '; echo
       echo '{"type":"result","session":"s","ok":true}';;
huge) head -c 8388609 /dev/zero | tr '\\000' ' '; sleep 30;;
esac`)
  const client = await start()
  const id = await client.open()
  assert.equal((await client.prompt(id, 'limit')).result.stopReason, 'end_turn')
  for (const [text, reason] of [['end', /denied/], ['error', /bad profile/], ['stderr', /startup failed/], ['huge', /8 MiB/]]) {
    const { error } = await client.prompt(id, text)
    assert.match(error.message, reason)
    assert.doesNotMatch(error.message, /secret123|tail_marker/)
    assert.ok(Buffer.byteLength(error.message) < 4200)
  }
})

test('reject unknown and unsafe startup arguments even around launch markers', () => {
  for (const flag of ['--yolo', '--dangerously-skip-permissions', '--sandbox=off', '--allow-shell', '--unknown', 'foreign']) {
    for (const args of [[flag, 'agent', 'stdio'], ['agent', flag, 'stdio'], [flag, '--version']]) {
      const run = spawnSync(process.execPath, [bridge, process.execPath, ...args], { encoding: 'utf8', timeout: 3000 })
      assert.equal(run.status, 1, args.join(' '))
      assert.match(run.stderr, /argument|option/i)
    }
  }
})

test('SIGTERM and broken stdout stop the child group without crashing', unix, async t => {
  const { start, cwd } = fixture(t, `
input=$(cat)
(sleep 0.6; touch "$input") &
echo '{"type":"delta","text":"running"}'
wait`)
  for (const text of ['term', 'pipe']) {
    const client = await start()
    const sessionId = await client.open()
    client.send('session/prompt', { sessionId, prompt: [{ type: 'text', text }] })
    assert.equal((await client.next()).params.update.content.text, 'running')
    if (text === 'term') client.child.kill('SIGTERM')
    else {
      client.child.stdout.destroy()
      client.send('x.ai/models/list', {})
    }
    assert.equal(await client.closed, 0)
  }
  await delay(800)
  for (const file of ['term', 'pipe']) assert.equal(existsSync(join(cwd, file)), false)
})

test('a backend that leaves processes behind gets them stopped, in its group or not', unix, async t => {
  // Each backend writes its result, records the PID of a sleeper it leaves behind, and
  // exits: the sleeper holds the pipes, ignores SIGTERM, or sits in a session of its own.
  const own = spawnSync('setsid', ['true']).status === 0
  const { start, cwd } = fixture(t, `
input=$(cat)
case "$input" in
  ignore) trap '' TERM; sleep 30 & echo $! > "$input";;
  other) setsid sleep 30 & echo $! > "$input";;
  *) sleep 30 & echo $! > "$input";;
esac
echo '{"type":"result","session":"saved","ok":true}'`)
  for (const mode of ['plain', 'ignore', ...(own ? ['other'] : [])]) {
    const client = await start()
    const id = await client.open()
    const { result, error } = await client.prompt(id, mode)
    assert.ifError(error)
    assert.equal(result.stopReason, 'end_turn', `${mode}: the pipes a sleeper holds must not hold the turn`)
    const pid = Number(readFileSync(join(cwd, mode), 'utf8'))
    for (let i = 0; i < 40 && alive(pid); i++) await delay(50)
    assert.equal(alive(pid), false, `${mode}: the sleeper outlived the backend`)
  }
})

test('SIGTERM asks the backend first and makes sure of what ignores it', unix, async t => {
  // Stopping the bridge asks the backend with SIGTERM, so its own handlers run, and
  // then makes sure of a backend that ignores it: KILL once the grace runs out.
  const { start, cwd } = fixture(t, `
input=$(cat)
if [ "$input" = ignore ]; then trap '' TERM; else trap 'touch asked' TERM; fi
sleep 30 &
echo '{"type":"delta","text":"running"}'
wait`)
  for (const text of ['ask', 'ignore']) {
    rmSync(join(cwd, 'asked'), { force: true })
    const client = await start()
    const sessionId = await client.open()
    client.send('session/prompt', { sessionId, prompt: [{ type: 'text', text }] })
    assert.equal((await client.next()).params.update.content.text, 'running')
    const started = Date.now()
    client.child.kill('SIGTERM')
    assert.equal(await client.closed, 0)
    assert.ok(Date.now() - started < 5000, `${text}: the bridge lingered after SIGTERM`)
    assert.equal(existsSync(join(cwd, 'asked')), text === 'ask', `${text}: the backend saw a TERM only when it handles one`)
  }
})

function alive(pid) {
  try { process.kill(pid, 0) }
  catch (err) { return err.code === 'EPERM' }
  try { return readFileSync(`/proc/${pid}/stat`, 'utf8').split(') ')[1][0] !== 'Z' }
  catch { return true }
}

test('a backend that exited unreaped is nothing left to stop', {
  // macOS answers kill(-pgid) with EPERM while the group holds only exited, unreaped
  // members: XNU's killpg1 walks past zombies and reports the empty walk as EPERM, and
  // that is the state a backend is in while its last lines are read. Linux signals such
  // a group without error, so its rule is emulated from /proc here; macOS runs the real
  // one in the cancel and malformed-stream tests above.
  skip: process.platform !== 'linux' || !existsSync('/proc/self/stat'), timeout: 10000
}, async t => {
  const { root, start } = fixture(t, `
input=$(cat)
echo '{"type":"tool_start","call_id":"t","name":"read_file"}'
echo 'invalid'
exit 1`)
  const shim = join(root, 'xnu-kill.mjs')
  writeFileSync(shim, `import { readdirSync, readFileSync } from 'node:fs'
const kill = process.kill
process.kill = (pid, sig) => {
  if (pid < 0) {
    const members = readdirSync('/proc').filter(name => /^\\d+$/.test(name)).map(name => {
      try { const stat = readFileSync('/proc/' + name + '/stat', 'utf8'); return stat.slice(stat.lastIndexOf(') ') + 2).split(' ') }
      catch { return null }
    }).filter(stat => stat && Number(stat[2]) === -pid)
    if (members.length && members.every(stat => stat[0] === 'Z')) throw Object.assign(new Error('kill EPERM'), { code: 'EPERM' })
  }
  return kill(pid, sig)
}`)
  const client = await start([], undefined, undefined, shim)
  const { error, updates } = await client.prompt(await client.open(), 'bad')
  assert.match(error.message, /Invalid CLI stream/)
  assert.deepEqual(updates.map(u => u.status), ['in_progress', 'failed'])
})
