/**
 * Made-up cases for the dashboard demo and its tests. Numbers are shown masked and were never real:
 * only their last three digits exist here.
 */
import { randomBytes } from 'node:crypto'
import { TENANT, reasonsFor, signalsFor, type Record_, type StandIn } from './core.ts'
import { supportReference } from './reference.ts'

export const SEED_KINDS = [
  'waiting', 'waiting_gaps', 'waiting_mismatch', 'waiting_no_checks', 'waiting_own', 'waiting_closing',
  'verified_valid', 'verified_expired', 'verified_not_requested', 'verified_never_requested', 'verified_consumed',
  'approved', 'approved_issued', 'approved_consumed', 'approved_blocked', 'approved_reason_gone', 'rejected',
  'expired_review', 'closed_sim_swap', 'queue_full', 'denied_sim_swap', 'denied_earlier_sim', 'unproven',
  'in_progress', 'other_tenant',
] as const
export type SeedKind = (typeof SEED_KINDS)[number]

/** What a fresh demo starts with, oldest first. */
export const DEMO_SEED: SeedKind[] = [
  'expired_review', 'queue_full', 'unproven', 'denied_sim_swap', 'rejected', 'verified_expired', 'approved',
  'verified_valid', 'waiting', 'waiting_gaps', 'waiting_mismatch', 'waiting_own', 'other_tenant',
]

const SCENARIO: Partial<Record<SeedKind, string>> = {
  waiting_gaps: 'review_missing_signals',
  waiting_mismatch: 'network_not_confirmed',
  denied_sim_swap: 'sim_swap_detected',
  unproven: 'denied',
  in_progress: 'network_unavailable',
}

/** `minutes`: how long ago the case was created. */
export function seed(standIn: StandIn, kind: SeedKind, digits: string, minutes: number): Record_ {
  const now = standIn.now()
  const at = now - minutes * 60_000
  const review = kind.startsWith('waiting') || kind.startsWith('approved') || ['rejected', 'expired_review', 'closed_sim_swap'].includes(kind)
  const scenario = SCENARIO[kind] ?? (review || kind === 'queue_full' ? 'manual_review' : 'network_confirms')
  const signals = kind === 'waiting_no_checks' ? undefined : signalsFor(scenario, at)
  const proven = !['unproven', 'denied_sim_swap', 'in_progress'].includes(kind)
  const record: Record_ = {
    id: `vrf_${randomBytes(16).toString('hex')}`,
    tenant: kind === 'other_tenant' ? 'demo-b' : TENANT,
    createdAt: at,
    initiatorRef: kind === 'waiting_own' ? 'staff_reviewer_b' : `seed_${randomBytes(6).toString('hex')}`,
    ip: '192.0.2.1',
    binding: 'seed'.padEnd(43, '_'),
    scenario,
    masked: `+44 ••••••• ${digits}`,
    reference: supportReference(),
    proven,
    ...(signals ? { signals } : {}),
    status: 'verified',
    nextActions: [],
    method: proven ? 'sms_otp' : null,
    networkCheck: { result: 'unavailable', reason: 'timeout' },
    systemDecision: 'allow',
    decision: 'allow',
    reasons: reasonsFor(signals),
    review: { state: 'not_required', version: 1, history: [] },
    evidence: {},
    expiresAt: at + 15 * 60_000,
    completedAt: at + 60_000,
    sends: 1,
    checkedUnknown: false,
    messages: [],
  }
  standIn.records.set(record.id, record)

  const finish = (status: string, decision: Record_['decision'], system: Record_['systemDecision']) => {
    Object.assign(record, { status, decision, systemDecision: system })
  }
  if (review || kind === 'other_tenant') {
    const closes = kind === 'waiting_closing' ? now + 4 * 60_000 : at + 20 * 60_000
    finish('manual_review', 'manual_review', 'manual_review')
    delete record.completedAt
    record.expiresAt = closes
    record.review = { state: 'pending', version: 1, requestedAt: at, expiresAt: closes, history: [] }
    standIn.log(record, { actor: { type: 'system' }, decision: 'sent_to_review', reason_codes: [...record.reasons] as never }, at)
  }
  if (kind.startsWith('approved')) {
    standIn.operators.decideAs('reviewer_a', record, 'approve', 'Customer details confirmed by the branch')
  }
  if (kind === 'rejected') standIn.operators.decideAs('reviewer_b', record, 'reject', '客戶已由客服確認不符')
  if (kind === 'closed_sim_swap') standIn.closeForSimSwap(record)
  if (kind === 'expired_review') standIn.expire(record)
  if (kind === 'queue_full') {
    record.reasons.push('review_queue_full')
    finish('unavailable', null, null)
  }
  if (kind === 'denied_sim_swap') finish('denied', 'deny', 'deny')
  if (kind === 'unproven') {
    record.reasons.push('tenant_policy')
    finish('denied', 'deny', 'deny')
  }
  if (kind === 'denied_earlier_sim') {
    record.signals = signalsFor('sim_swap_unavailable', at)
    record.reasons = ['sim_swap_detected']
    finish('denied', 'deny', 'deny')
  }
  if (kind === 'in_progress') {
    finish('code_sent', null, null)
    delete record.completedAt
    record.expiresAt = now + 14 * 60_000
  }

  const issued = (ago: number) => ({ issuedAt: now - ago * 1000, expiresAt: now - ago * 1000 + 120_000 })
  if (kind === 'verified_valid' || kind === 'approved_issued') record.evidence = issued(1)
  if (kind === 'verified_expired') record.evidence = issued(600)
  if (kind === 'verified_not_requested') record.evidence = { collectBy: now + 5 * 60_000 }
  if (kind === 'verified_never_requested') record.evidence = { collectBy: now - 1000 }
  if (kind === 'verified_consumed' || kind === 'approved_consumed') {
    record.evidence = { ...issued(300), consumedAt: now - 299_000 }
  }
  if (kind === 'approved_blocked') {
    record.evidence = { ...issued(300), blockedAt: now - 60_000 }
    standIn.log(record, {
      actor: { type: 'operator', id: standIn.operators.accounts.reviewer_b.id, display_name: 'Test Reviewer B' },
      decision: 'evidence_blocked',
      reason: 'Approved against the wrong request',
    })
  }
  if (kind === 'approved_reason_gone') {
    const entry = record.review.history[0]!
    delete entry.reason
    entry.actor.display_name = 'Former Test Reviewer'
  }
  return record
}

export function seedAll(standIn: StandIn, kinds: SeedKind[] = DEMO_SEED): string[] {
  return kinds.map((kind, i) => {
    const digits = String(210 + i * 7).padStart(3, '0')
    // Oldest first; waiting cases stay well inside their 20 minutes.
    return seed(standIn, kind, digits, kind.startsWith('waiting') || kind === 'other_tenant' ? Math.min(kinds.length - i, 14) : (kinds.length - i) * 3 + 25).id
  })
}
