// The real mockly binary for the end-to-end tests: the first of these
// variables that is set (go build -o /tmp/mockly ./cmd/mockly from the repo
// root). Without one the tests skip locally, but on CI (CI=true) that is a
// failing test, not a quiet pass.
import { it } from 'vitest'

export function realBinary(...vars: string[]): string | undefined {
  for (const v of vars) {
    if (process.env[v]) return process.env[v]
  }
  if (process.env.CI?.toLowerCase() === 'true') {
    it(`has a mockly binary (${vars.join(' or ')})`, () => {
      throw new Error(`${vars.join(' or ')} is not set on CI: build mockly and point MOCKLY_BINARY at it`)
    })
  }
  return undefined
}
