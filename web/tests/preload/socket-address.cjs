/**
 * Tests only. Loaded before `preload/peer.cjs`, it changes what a server's sockets report, so that a test can
 * stand for a browser at a made-up public address. The file named by TG_TEST_PEERS is JSON from the real
 * address to the one to report (`*` for any other), read each time so that a test can change it.
 */
'use strict'
const net = require('node:net')
const { readFileSync } = require('node:fs')

const file = process.env.TG_TEST_PEERS
if (file) {
  // The prototype's own property cannot be redefined, so each accepted connection gets one of its own.
  const real = Object.getOwnPropertyDescriptor(net.Socket.prototype, 'remoteAddress').get
  const emit = net.Server.prototype.emit
  net.Server.prototype.emit = function (event, socket, ...rest) {
    if (event === 'connection') {
      Object.defineProperty(socket, 'remoteAddress', {
        configurable: true,
        get() {
          const address = real.call(socket)
          const map = JSON.parse(readFileSync(file, 'utf8'))
          return map[address] ?? map['*'] ?? address
        },
      })
    }
    return emit.call(this, event, socket, ...rest)
  }
}
