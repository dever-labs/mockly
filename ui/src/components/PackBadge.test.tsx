import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { PackBadge } from './PackBadge'

describe('PackBadge', () => {
  it('names the pack and says the entry is read-only', () => {
    render(<PackBadge source="reg.example.com/acme/pay" />)
    const badge = screen.getByText('pack reg.example.com/acme/pay · read-only')
    expect(badge).toHaveAttribute('title', expect.stringContaining('Read-only: comes from pack reg.example.com/acme/pay'))
    expect(badge.title).toMatch(/override it by defining an entry with the same id/)
  })
})
