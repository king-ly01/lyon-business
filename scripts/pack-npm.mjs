#!/usr/bin/env node
// Packs one offline, self-contained npm tarball per platform from dist/ binaries.
//
//   node scripts/pack-npm.mjs <dist-dir> <out-dir> <version>
//
// Output: lyon-business-<os>-<npmArch>.tgz, each containing
// vendor/lyon-business-<os>-<npmArch>[.exe] + bin/lyon-business.js + package.json.
// No network access; the tarballs are attached to the GitHub release.
import { spawnSync } from 'node:child_process'
import { chmodSync, copyFileSync, existsSync, mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const [distDir, outDir, version] = process.argv.slice(2)
if (!distDir || !outDir || !version) {
  console.error('usage: node scripts/pack-npm.mjs <dist-dir> <out-dir> <version>')
  process.exit(2)
}
const here = dirname(fileURLToPath(import.meta.url))
const dist = resolve(distDir)
const out = resolve(outDir)
mkdirSync(out, { recursive: true })
const launcher = readFileSync(join(here, '..', 'npm', 'lyon-business', 'bin', 'lyon-business.js'), 'utf8')
const goArch = { x64: 'amd64', arm64: 'arm64' }
const targets = [
  ['linux', 'x64'], ['linux', 'arm64'],
  ['darwin', 'x64'], ['darwin', 'arm64'],
  ['win32', 'x64'], ['win32', 'arm64'],
]
for (const [os, arch] of targets) {
  const ext = os === 'win32' ? '.exe' : ''
  const src = join(dist, `lyon-business-${os === 'win32' ? 'windows' : os}-${goArch[arch]}${ext}`)
  if (!existsSync(src)) { console.error(`skip ${os}-${arch}: missing ${src}`); continue }
  const stage = join(tmpdir(), `lyon-business-npm-${os}-${arch}-${process.pid}`)
  rmSync(stage, { recursive: true, force: true })
  mkdirSync(join(stage, 'vendor'), { recursive: true })
  mkdirSync(join(stage, 'bin'), { recursive: true })
  copyFileSync(src, join(stage, 'vendor', `lyon-business-${os}-${arch}${ext}`))
  writeFileSync(join(stage, 'bin', 'lyon-business.js'), launcher)
  chmodSync(join(stage, 'bin', 'lyon-business.js'), 0o755)
  writeFileSync(join(stage, 'package.json'), JSON.stringify({
    name: '@king-ly01/lyon-business',
    version,
    description: 'Lyon Business — All-In standard-terminal AI coding CLI (self-contained binaries).',
    license: 'MIT',
    bin: { 'lyon-business': 'bin/lyon-business.js' },
    files: ['bin', 'vendor'],
    engines: { node: '>=18' },
    os: [os],
    cpu: [arch],
    publishConfig: { access: 'public' },
  }, null, 2) + '\n')
  const r = spawnSync('npm', ['pack', '--pack-destination', out], { cwd: stage, stdio: 'inherit' })
  if (r.status !== 0) { console.error(`npm pack failed for ${os}-${arch}`); process.exit(r.status ?? 1) }
  const packed = join(out, `king-ly01-lyon-business-${version}.tgz`)
  const tgz = join(out, `lyon-business-${os}-${arch}.tgz`)
  if (existsSync(tgz)) rmSync(tgz)
  renameSync(packed, tgz)
  rmSync(stage, { recursive: true, force: true })
  console.log(`wrote ${tgz}`)
}
