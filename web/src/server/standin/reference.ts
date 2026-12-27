/** The stand-in's support references: `TG-` and 6 to 12 of 0-9A-Z, never more than 5 digits in a row. */
import { randomInt } from 'node:crypto'

const CHARACTERS = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ'
const LENGTH = 8

export function supportReference(): string {
  for (;;) {
    const body = Array.from({ length: LENGTH }, () => CHARACTERS[randomInt(CHARACTERS.length)]).join('')
    // Six digits in a row could be read as a code or part of a number: draw again.
    if (!/\d{6}/.test(body)) return `TG-${body}`
  }
}
