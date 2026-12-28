/**
 * Tests only. Loaded after `preload/peer.cjs`, it writes the random value to the file named by TG_TEST_STAMP,
 * so that a test can look for it in everything the server sends and prints.
 */
'use strict'
if (process.env.TG_TEST_STAMP) {
  require('node:fs').writeFileSync(process.env.TG_TEST_STAMP, globalThis[Symbol.for('telcoguard.peer-stamp')])
}
