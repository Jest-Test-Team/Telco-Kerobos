/**
 * Loaded into the web server with `node --require`, before Next.js. Next.js gives a route no way to see who is
 * connected, and passes on an `X-Forwarded-For` the browser wrote. So this writes the socket's address into
 * `x-tg-peer` on every request, over anything sent under that name, behind a random value made here.
 * `src/server/peer.ts` believes the header only with that value: in a server started without this file, or on a
 * path that does not go through here, there is no address rather than one the browser chose.
 */
'use strict'
const http = require('node:http')
const { randomBytes } = require('node:crypto')

const STAMP = Symbol.for('telcoguard.peer-stamp')

if (!globalThis[STAMP]) {
  const stamp = randomBytes(32).toString('base64url')
  Object.defineProperty(globalThis, STAMP, { value: stamp })
  const emit = http.Server.prototype.emit
  http.Server.prototype.emit = function (event, request, ...rest) {
    if (event === 'request' || event === 'upgrade') {
      delete request.headers['x-tg-peer']
      const address = request.socket.remoteAddress
      if (address) request.headers['x-tg-peer'] = `${stamp} ${address}`
    }
    return emit.call(this, event, request, ...rest)
  }
}
