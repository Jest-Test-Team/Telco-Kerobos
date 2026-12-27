/**
 * How to reach a running phase 1 service, from the environment:
 * TG_REAL_URL (its loopback address) and TG_REAL_KEYS (the path of the demo-keys.json it wrote).
 */
import { readFileSync } from 'node:fs'

export function realService() {
  const url = process.env['TG_REAL_URL']
  const path = process.env['TG_REAL_KEYS']
  if (!url || !path) throw new Error('set TG_REAL_URL and TG_REAL_KEYS')
  const file = JSON.parse(readFileSync(path, 'utf8'))
  const tenant = file.tenants.find((t: { name: string }) => t.name === 'demo-a')
  const key: string = tenant.keys.find((k: { name: string }) => k.name === 'full').key
  return { url, key }
}

/**
 * A fictional number from +447700900000 to +447700900999. The simulated operator gives numbers ending
 * 200 to 699 their own SIM swap answers, so only the others are used; a scenario then decides alone.
 */
const plain = Array.from({ length: 1000 }, (_, n) => n).filter((n) => n < 200 || n >= 700)
let next = Math.floor(Math.random() * plain.length)
export const freshNumber = () => `07700 900${String(plain[next++ % plain.length]).padStart(3, '0')}`
