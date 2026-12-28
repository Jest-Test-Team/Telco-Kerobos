/** Who is connected to this web server, as `preload/peer.cjs` saw it. */
import 'server-only'
import { isIP } from 'node:net'

const shared = globalThis as unknown as Record<symbol, unknown> & { telcoguardPeerWarned?: boolean }
const STAMP = Symbol.for('telcoguard.peer-stamp')

/**
 * One bare IP address, or nothing. Only the socket's own address: `X-Forwarded-For` and every other header of
 * the request is something its sender wrote. Behind a reverse proxy this is therefore the proxy's address.
 */
export function peerAddress(request: { headers: Headers }): string | undefined {
  const stamp = shared[STAMP]
  if (typeof stamp !== 'string') {
    if (!shared.telcoguardPeerWarned) {
      shared.telcoguardPeerWarned = true
      console.warn('started without preload/peer.cjs: the service is not told the address of any browser')
    }
    return undefined
  }
  const value = request.headers.get('x-tg-peer')
  if (!value?.startsWith(`${stamp} `)) return undefined
  // A link-local address carries its interface (`%en0`); an IPv4 client of an IPv6 socket reads `::ffff:`.
  const address = value.slice(stamp.length + 1).replace(/%.*$/, '').replace(/^::ffff:(?=\d+\.\d+\.\d+\.\d+$)/i, '')
  return isIP(address) ? address : undefined
}
