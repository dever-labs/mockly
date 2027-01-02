import { describe, it, expect } from 'vitest'
import { spawn } from 'node:child_process'
import { writeFileSync, chmodSync, mkdtempSync, readFileSync, existsSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

const binPath = fileURLToPath(new URL('../bin/mockly.mjs', import.meta.url))

/**
 * Writes a fake "mockly" binary (a shell script) that just echoes its argv,
 * so these tests can verify argument forwarding / exit code propagation
 * without needing a real platform binary or network access.
 */
function makeFakeBinary(script: string): string {
  const dir = mkdtempSync(join(tmpdir(), 'mockly-cli-test-'))
  const path = join(dir, 'fake-mockly')
  writeFileSync(path, `#!/bin/sh\n${script}\n`)
  chmodSync(path, 0o755)
  return path
}

interface CliResult { code: number | null; signal: NodeJS.Signals | null; stdout: string; stderr: string }

/**
 * Runs the CLI wrapper. With onStdout, calls it with the wrapper's process and
 * its output so far on every chunk (to signal it once the fake is ready).
 */
function runCli(
  args: string[],
  env: NodeJS.ProcessEnv,
  onStdout?: (proc: ReturnType<typeof spawn>, stdout: string) => void,
): Promise<CliResult> {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [binPath, ...args], { env })
    let stdout = ''
    let stderr = ''
    child.stdout.on('data', (d) => {
      stdout += d.toString()
      onStdout?.(child, stdout)
    })
    child.stderr.on('data', (d) => (stderr += d.toString()))
    child.on('error', reject)
    child.on('exit', (code, signal) => resolve({ code, signal, stdout, stderr }))
  })
}

/** Whether a process with this PID is still running. */
function alive(pid: number): boolean {
  try {
    process.kill(pid, 0)
    return true
  } catch {
    return false
  }
}

describe('mockly CLI', () => {
  it('forwards argv to the resolved binary', async () => {
    const fake = makeFakeBinary('echo "args: $@"')
    const { code, stdout } = await runCli(['start', '--config', 'mockly.yaml'], {
      ...process.env,
      MOCKLY_BINARY_PATH: fake,
    })
    expect(code).toBe(0)
    expect(stdout).toContain('args: start --config mockly.yaml')
  })

  it('propagates the binary non-zero exit code', async () => {
    const fake = makeFakeBinary('exit 3')
    const { code } = await runCli([], { ...process.env, MOCKLY_BINARY_PATH: fake })
    expect(code).toBe(3)
  })

  it('fails clearly when MOCKLY_BINARY_PATH points at a missing binary', async () => {
    const missing = join(mkdtempSync(join(tmpdir(), 'mockly-cli-test-')), 'no-such-mockly')
    const { code, stderr } = await runCli(['start'], { ...process.env, MOCKLY_BINARY_PATH: missing })
    expect(code).toBe(1)
    expect(stderr).toContain('mockly: MOCKLY_BINARY_PATH is set to')
    expect(stderr).toContain('does not exist')
  })

  it('fails clearly when the binary cannot be launched', async () => {
    const fake = makeFakeBinary('echo never')
    chmodSync(fake, 0o644) // not executable
    const { code, stderr } = await runCli([], { ...process.env, MOCKLY_BINARY_PATH: fake })
    expect(code).toBe(1)
    expect(stderr).toContain(`mockly: failed to launch binary at ${fake}`)
  })

  it('forwards SIGTERM to the binary and exits with its code', async () => {
    // The trap runs once the foreground sleep returns, so keep it short.
    const fake = makeFakeBinary(`trap 'echo got-term; exit 7' TERM\necho ready\nwhile :; do sleep 0.05; done`)
    const { code, stdout } = await runCli([], { ...process.env, MOCKLY_BINARY_PATH: fake }, (proc, out) => {
      if (out.includes('ready') && !out.includes('got-term')) proc.kill('SIGTERM')
    })
    expect(stdout).toContain('got-term')
    expect(code).toBe(7)
  })

  it('re-raises the signal that killed the binary, leaving no orphan', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'mockly-cli-test-'))
    const pidFile = join(dir, 'pid')
    // exec: the sleep is the binary's process, killed by the forwarded signal.
    const fake = makeFakeBinary(`echo $$ > '${pidFile}'\necho ready\nexec sleep 30`)
    let sent = false
    const { signal } = await runCli([], { ...process.env, MOCKLY_BINARY_PATH: fake }, (proc, out) => {
      if (out.includes('ready') && !sent) {
        sent = true
        proc.kill('SIGTERM')
      }
    })
    expect(signal).toBe('SIGTERM')
    expect(existsSync(pidFile)).toBe(true)
    expect(alive(Number(readFileSync(pidFile, 'utf-8').trim()))).toBe(false)
  })

  it('kills the binary on a second SIGINT while it is still shutting down', async () => {
    // A binary that ignores the first Ctrl-C (as a slow graceful shutdown would).
    const fake = makeFakeBinary(`trap 'echo got-int' INT\necho ready\nwhile :; do sleep 0.05; done`)
    let sent = 0
    const { signal, stdout } = await runCli([], { ...process.env, MOCKLY_BINARY_PATH: fake }, (proc, out) => {
      if (out.includes('ready') && sent === 0) {
        sent = 1
        proc.kill('SIGINT')
      } else if (out.includes('got-int') && sent === 1) {
        sent = 2
        proc.kill('SIGINT')
      }
    })
    expect(stdout).toContain('got-int')
    expect(signal).toBe('SIGKILL')
  })
})
