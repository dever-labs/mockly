// The fake mockly the unit tests start instead of the real binary: the Go
// program in clients/fake-mockly, shared by every SDK (see its main.go for
// the files beside it that drive it). MOCKLY_FAKE_BINARY names a built one;
// otherwise it is built here with `go build`, once per test file.
import { spawnSync } from 'child_process'
import { chmodSync, copyFileSync, mkdtempSync } from 'fs'
import { tmpdir } from 'os'
import { dirname, join, resolve } from 'path'
import { fileURLToPath } from 'url'

const EXE = process.platform === 'win32' ? '.exe' : ''
const SOURCE = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..', 'fake-mockly')

let built: string | undefined

/**
 * The fake's path, or why it is unavailable: without Go the tests that need
 * it skip locally but fail on CI (CI=true).
 */
function fakeBinary(): { path?: string; reason?: string } {
  if (process.env.MOCKLY_FAKE_BINARY) return { path: process.env.MOCKLY_FAKE_BINARY }
  if (built) return { path: built }
  const out = join(mkdtempSync(join(tmpdir(), 'mockly-node-fake-')), `fake-mockly${EXE}`)
  const res = spawnSync('go', ['build', '-o', out, '.'], { cwd: SOURCE, encoding: 'utf-8' })
  if (res.error) {
    const reason = `go is needed to build the fake mockly (${res.error.message}); or set MOCKLY_FAKE_BINARY`
    if (process.env.CI?.toLowerCase() === 'true') throw new Error(reason)
    return { reason }
  }
  if (res.status !== 0) throw new Error(`go build of ${SOURCE} failed:\n${res.stdout}${res.stderr}`)
  built = out
  return { path: out }
}

const fake = fakeBinary()

/** True when the fake cannot be built here (no Go, not on CI): skip. */
export const noFake = fake.path === undefined
if (noFake) console.warn(`skipping the fake-mockly tests: ${fake.reason}`)

/** Copies the fake into dir as mockly[.exe], so its control files sit beside it, and returns its path. */
export function installFake(dir: string): string {
  const bin = join(dir, `mockly${EXE}`)
  copyFileSync(fake.path!, bin)
  chmodSync(bin, 0o755)
  return bin
}
