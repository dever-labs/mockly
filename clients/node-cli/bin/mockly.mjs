#!/usr/bin/env node
// `npx @dever-labs/mockly-cli <args>` (aliased as `mockly` via the "bin"
// field) — resolves the Mockly binary for the current platform (downloading
// it on first run if needed, exactly like @dever-labs/mockly-driver does for
// test suites) and execs it with all CLI args forwarded, e.g.:
//
//   npx @dever-labs/mockly-cli start --config mockly.yaml
//   npx @dever-labs/mockly-cli preset use keycloak
import { spawn } from 'node:child_process'
import { install, getBinaryPath } from '@dever-labs/mockly-driver'

const FORWARDED_SIGNALS = ['SIGINT', 'SIGTERM', 'SIGHUP']

async function main() {
  const binPath = getBinaryPath() ?? (await install())
  const args = process.argv.slice(2)

  const child = spawn(binPath, args, { stdio: 'inherit' })

  // Pass termination signals on to mockly so it shuts down with this
  // wrapper instead of being orphaned (a Ctrl-C in a terminal reaches both
  // already; a `kill` or a process manager's SIGTERM reaches only us).
  const forward = (signal) => child.kill(signal)
  for (const signal of FORWARDED_SIGNALS) process.on(signal, forward)

  child.on('error', (err) => {
    for (const s of FORWARDED_SIGNALS) process.off(s, forward)
    console.error(`mockly: failed to launch binary at ${binPath}: ${err.message}`)
    process.exitCode = 1
  })

  child.on('exit', (code, signal) => {
    for (const s of FORWARDED_SIGNALS) process.off(s, forward)
    if (signal) {
      // Re-raise the same signal so the parent shell sees the expected
      // termination cause (e.g. Ctrl-C) instead of a plain non-zero exit.
      process.kill(process.pid, signal)
      return
    }
    process.exitCode = code ?? 1
  })
}

main().catch((err) => {
  console.error(`mockly: ${err?.message ?? err}`)
  process.exitCode = 1
})
