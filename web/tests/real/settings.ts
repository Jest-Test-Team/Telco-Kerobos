/**
 * How to reach a running phase 1 service, from the environment:
 * TG_REAL_URL (its loopback address) and TG_REAL_KEYS (the path of the demo-keys.json it wrote).
 */
import { createHash, randomBytes, randomInt } from 'node:crypto'
import { readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

export function realService() {
  const url = process.env['TG_REAL_URL']
  const path = process.env['TG_REAL_KEYS']
  if (!url || !path) throw new Error('set TG_REAL_URL and TG_REAL_KEYS')
  const file = JSON.parse(readFileSync(path, 'utf8'))
  const tenant = file.tenants.find((t: { name: string }) => t.name === 'demo-a')
  const key: string = tenant.keys.find((k: { name: string }) => k.name === 'full').key
  return { url, key, tenantId: String(tenant.tenant_id) }
}

/**
 * A fictional number from +447700900000 to +447700900999 that no test has used against this database.
 * The service remembers what happened to a number (a SIM swap for 10 days), so one used twice can be
 * refused where a later test expects a code. The simulated operator gives numbers ending 200 to 699
 * their own SIM swap answers, so only the others are used; a scenario then decides alone.
 *
 * How many were drawn is kept in a temporary file named after the database's tenant, because the two
 * halves of the run, and each new Playwright worker, are separate processes. They never run at once.
 */
export function freshNumber(): string {
  const plain = Array.from({ length: 1000 }, (_, n) => n).filter((n) => n < 200 || n >= 700)
  const name = createHash('sha256').update(realService().tenantId).digest('hex').slice(0, 16)
  const file = join(tmpdir(), `telcoguard-test-numbers-${name}`)
  let used = 0
  try {
    used = Number(readFileSync(file, 'utf8'))
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error
  }
  if (!(used < plain.length)) throw new Error('every test number has been used: start from a fresh database')
  writeFileSync(file, String(used + 1))
  return `07700 900${String(plain[used]).padStart(3, '0')}`
}

/**
 * A case waits 20 minutes and the tenant may have 20 waiting, so a test closes what it queued. There are
 * no operator routes yet; the contract's other way is a later check that finds a SIM swap, which closes
 * every waiting case for that number. Closing a number with nothing waiting does no harm.
 */
export async function closeWaitingCases(number: string): Promise<void> {
  const { url, key } = realService()
  const binding = randomBytes(32).toString('base64url')
  const response = await fetch(`${url}/v1/verifications`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${key}`, 'Content-Type': 'application/json',
      'Idempotency-Key': randomBytes(16).toString('hex'),
    },
    body: JSON.stringify({
      phone_number: number, country: 'GB', methods: ['sms_otp'], purpose: 'transaction', audience: 'routekit',
      transaction: { id: `txn_${randomBytes(8).toString('hex')}`, digest: randomBytes(32).toString('base64url') },
      session_binding: binding, initiator_ref: `demo_${randomBytes(8).toString('hex')}`,
      end_user_ip: `10.${randomInt(256)}.${randomInt(256)}.${randomInt(1, 255)}`, demo_scenario: 'sim_swap_detected',
    }),
  })
  const answer = (await response.json()) as { status?: unknown }
  if (response.status !== 201 || answer.status !== 'denied') {
    throw new Error(`could not close the waiting cases: ${response.status} ${String(answer.status)}`)
  }
}
