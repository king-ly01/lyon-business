#!/usr/bin/env node
// Self-contained launcher: runs the vendored lyon-business binary for this
// platform and exits with its status. No network access, no postinstall.
import { spawnSync } from 'node:child_process'
import { existsSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const here = dirname(fileURLToPath(import.meta.url))
const platform = process.platform
const arch = process.arch
const ext = platform === 'win32' ? '.exe' : ''
const binary = join(here, '..', 'vendor', `lyon-business-${platform}-${arch}${ext}`)

if (!existsSync(binary)) {
  const supported = ['darwin-x64', 'darwin-arm64', 'linux-x64', 'linux-arm64', 'win32-x64', 'win32-arm64']
  process.stderr.write(
    `lyon-business: no vendored binary for ${platform}-${arch}.\n` +
      `Expected ${binary}\n` +
      `Supported: ${supported.join(', ')}\n` +
      'Reinstall with npm install -g @king-ly01/lyon-business, or install a release binary directly:\n' +
      '  curl -fsSL https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.sh | sh\n'
  )
  process.exit(1)
}

const result = spawnSync(binary, process.argv.slice(2), { stdio: 'inherit' })
if (result.error) {
  process.stderr.write(`lyon-business: ${result.error.message}\n`)
  process.exit(1)
}
process.exit(result.status ?? 1)
