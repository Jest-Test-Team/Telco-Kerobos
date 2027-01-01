import { afterEach, describe, expect, test, vi } from 'vitest'
import { peerAddress } from '../../src/server/peer'

const STAMP = Symbol.for('telcoguard.peer-stamp')
const shared = globalThis as unknown as Record<symbol, unknown> & { telcoguardPeerWarned?: boolean }
const from = (value?: string) => peerAddress({ headers: new Headers(value === undefined ? {} : { 'x-tg-peer': value }) })

describe('the address of who is connected', () => {
  afterEach(() => {
    delete shared[STAMP]
    delete shared.telcoguardPeerWarned
    vi.restoreAllMocks()
  })

  test.each([
    ['secret 198.51.100.7', '198.51.100.7'],
    ['secret 2001:db8::7', '2001:db8::7'],
    ['secret ::ffff:198.51.100.7', '198.51.100.7'],
    ['secret fe80::1%en0', 'fe80::1'],
    ['secret 198.51.100.7:80', undefined],
    ['secret 198.51.100.7, 203.0.113.9', undefined],
    ['secret [2001:db8::7]', undefined],
    ['guess 198.51.100.7', undefined],
    ['secret198.51.100.7', undefined],
    ['198.51.100.7', undefined],
    [undefined, undefined],
  ])('%s is read as %s', (value, expected) => {
    shared[STAMP] = 'secret'
    expect(from(value)).toBe(expected)
  })

  test('without the preload there is none, and it is said once', () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    for (const value of ['undefined 203.0.113.9', ' 203.0.113.9', '203.0.113.9']) expect(from(value)).toBeUndefined()
    expect(warn).toHaveBeenCalledTimes(1)
  })
})
