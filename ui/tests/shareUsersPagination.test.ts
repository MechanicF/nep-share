import { describe, expect, it } from 'vitest'
import { buildShareUserListQuery } from '../src/api/index'

describe('buildShareUserListQuery', () => {
  it('returns an empty string for a bare call (legacy bare-array response)', () => {
    expect(buildShareUserListQuery({})).toBe('')
  })

  it('builds page/limit parameters', () => {
    expect(buildShareUserListQuery({ page: 2, limit: 50 })).toBe('?page=2&limit=50')
  })

  it('passes limit=all through for a full-list fetch', () => {
    expect(buildShareUserListQuery({ limit: 'all' })).toBe('?limit=all')
  })

  it('includes the search query and status filter', () => {
    expect(buildShareUserListQuery({ page: 1, limit: 50, q: 'alpha', status: 'disabled' })).toBe(
      '?page=1&limit=50&q=alpha&status=disabled',
    )
  })

  it('omits an empty query and the all status', () => {
    expect(buildShareUserListQuery({ q: '', status: 'all' })).toBe('')
  })

  it('URL-encodes the search query', () => {
    expect(buildShareUserListQuery({ q: 'a b&c' })).toBe('?q=a+b%26c')
  })
})
