/** D2: the decision panel and blocking evidence, every state in the draft, in both languages. */
import {
  GOOD_REASON, LOCALES, TEXT, another, button, choose, confirm, confirmButton, decision, dialog, expect, heading, openCase,
  expectEvidence, pick, problemReply, reasonBox, screen, shownCase, signIn, test, timeText,
  withOwnRead,
} from './dashboard-helpers.ts'

type Page = Parameters<typeof decision>[0]
type Service = import('./dashboard-helpers.ts').Service

const operations = async (service: Service, ...wanted: string[]) => (await service.log()).filter((r) => wanted.includes(r.operation))
const caseReads = async (service: Service) => (await operations(service, 'case')).length
const readsAndWrites = async (service: Service) => (await operations(service, 'case', 'decision')).map((r) => r.operation)
const keysSent = async (service: Service, write: 'decision' | 'block') => (await operations(service, write)).map((r) => r.headers['Idempotency-Key'])

/** Keeps the screen's reads of the case waiting in the browser until the test lets them go. */
async function holdReads(page: Page) {
  let release!: () => void
  let asked!: () => void
  const gate = new Promise<void>((resolve) => (release = resolve))
  const arrived = new Promise<void>((resolve) => (asked = resolve))
  await page.route('**/api/operator/verifications/*', async (route) => {
    asked()
    await gate
    await route.continue()
  })
  return { arrived, release }
}

/** The press ids this tab sends, as they leave the browser. */
function pressIds(page: Page) {
  const ids: string[] = []
  page.on('request', (request) => {
    if (request.method() !== 'POST') return
    const id = (request.postDataJSON() as { press_id?: string } | null)?.press_id
    if (id) ids.push(id)
  })
  return ids
}

/** Another reviewer signs in from a second tab of the same browser, without this tab hearing of it yet. */
async function takeOver(page: Page, locale: Parameters<typeof signIn>[1]) {
  // Held off so that a timed session read cannot notice the change half way.
  await page.route('**/api/operator/session', (route) => route.abort())
  await page.context().clearCookies({ name: /tg_/ })
  const other = await page.context().newPage()
  await signIn(other, locale, 'reviewer_b')
  await other.close()
  await page.unroute('**/api/operator/session')
}

for (const locale of LOCALES) {
  const t = TEXT[locale]
  const panel = (page: Parameters<typeof decision>[0]) => decision(page)

  test.describe(`${locale}: D2 decision`, () => {
    test('ready: empty reason, equal buttons, nothing preselected', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_gaps')
      await expect(reasonBox(page, locale)).toHaveValue('')
      const [a, r] = [panel(page).getByRole('button', { name: t.approve }), panel(page).getByRole('button', { name: t.reject })]
      expect(await a.getAttribute('class')).toBe(await r.getAttribute('class'))
      await expect(a).not.toBeFocused()
      await expect(panel(page).getByTestId('gaps').getByRole('listitem')).toHaveCount(2)
      await screen(page, locale)
    })

    test('a different reported number is listed first', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_mismatch')
      await choose(page, locale, 'approve')
      await expect(dialog(page).getByTestId('gaps').getByRole('listitem').first()).toContainText(t.detected)
      await expect(dialog(page).getByRole('checkbox')).toHaveCount(0)
      await screen(page, locale)
    })

    test('sign-in about to become too old, then too old while typing', async ({ page, service }) => {
      await page.clock.install()
      await openCase(page, locale, service, 'waiting')
      await service.control('advance', { seconds: 4 * 60 + 10 })
      await page.clock.fastForward((4 * 60 + 10) * 1000)
      await expect(panel(page)).toContainText(t.lastMinute)
      await reasonBox(page, locale).fill(GOOD_REASON)
      await screen(page, locale)
      await service.control('advance', { seconds: 60 })
      await page.clock.fastForward(60_000)
      await expect(panel(page)).toContainText(t.lapsed)
      await expect(panel(page).getByRole('textbox')).toHaveCount(0)
      await screen(page, locale)
      await button(page, t.signInAgain).click()
      await pick(page, 'reviewer_a')
      await expect(reasonBox(page, locale)).toHaveValue('')
    })

    test('your own case', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_own', 'reviewer_b')
      await expect(panel(page)).toContainText(t.ownCase)
      await expect(panel(page).getByRole('button')).toHaveCount(0)
      await screen(page, locale)
    })

    test('closing soon is shown and announced once', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_closing')
      const closes = (await shownCase(page)).review.expires_at!
      await expect(panel(page).locator('[aria-live="polite"]')).toContainText(await timeText(page, locale, t.closing, closes))
      await screen(page, locale)
    })

    test('time runs out while the case is open', async ({ page, service }) => {
      await page.clock.install()
      await withOwnRead(page, () => openCase(page, locale, service, 'waiting_closing'))
      await reasonBox(page, locale).fill(GOOD_REASON)
      await service.control('advance', { seconds: 4 * 60 + 1 })
      await page.clock.fastForward((4 * 60 + 1) * 1000)
      await expect(heading(page, t.reviewExpired)).toBeVisible()
      const closed = (await shownCase(page)).review.expires_at!
      await expect(panel(page)).toContainText(await timeText(page, locale, t.ranOutOpen, closed))
      await expect(panel(page).getByRole('textbox')).toHaveCount(0)
      await expect(heading(page, t.reviewExpired)).toBeVisible()
      await screen(page, locale)
    })

    test('closed by a SIM swap found later', async ({ page, service }) => {
      const id = await openCase(page, locale, service, 'waiting')
      await choose(page, locale, 'approve')
      await service.control('decide-case', { id, decision: 'sim_swap' })
      await confirm(page, locale, 'approve')
      await expect(heading(page, t.closedSim)).toBeVisible()
      const found = (await shownCase(page)).review.history!.find((h) => h.decision === 'closed_sim_swap')!.decided_at
      await expect(panel(page)).toContainText(await timeText(page, locale, t.closedLater, found))
      await expect(page.getByTestId('notice')).toContainText(t.notPending)
      await expect(heading(page, t.closedSim)).toBeVisible()
      await screen(page, locale)
    })

    test('a reason that is missing, short, long or personal never opens the confirmation', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      for (const reason of ['', 'abcd', 'x'.repeat(201), 'called 07700 900 123', 'from a@b.example']) {
        await reasonBox(page, locale).fill(reason)
        await panel(page).getByRole('button', { name: t.approve }).click()
        await expect(panel(page).getByText(t.badReason)).toBeVisible()
        await expect(reasonBox(page, locale)).toBeFocused()
        await expect(reasonBox(page, locale)).toHaveAttribute('aria-invalid', 'true')
        await expect(dialog(page)).toHaveCount(0)
      }
      await screen(page, locale)
      expect((await service.log()).filter((r) => r.operation === 'decision')).toEqual([])
    })

    test('each unanswered press keeps its own key, whatever is pressed in between', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      const other = `${GOOD_REASON} again`
      // A, B, A with no answer, more answers that settle nothing, then a definite refusal: A keeps one key until then.
      const presses = [
        ['reject', GOOD_REASON, 500, 'internal_error'], // A, and its answer is lost on the way back
        ['approve', GOOD_REASON, 500, 'internal_error'], // B: another decision
        ['reject', GOOD_REASON, 429, 'rate_limited'], // A
        ['reject', GOOD_REASON, 503, 'service_unavailable'], // A
        ['approve', GOOD_REASON, 409, 'idempotency_in_progress'], // B
        ['reject', other, 500, 'internal_error'], // C: another reason
        ['reject', GOOD_REASON, 403, 'forbidden'], // A: refused before the key is looked at
        ['reject', GOOD_REASON, 404, 'not_found'], // A
        ['reject', GOOD_REASON, 403, 'csrf_failed'], // A
        ['reject', GOOD_REASON, 422, 'idempotency_mismatch'], // A is answered for good
        ['reject', GOOD_REASON, 500, 'internal_error'], // the same content is now a new request
      ] as const
      await page.route('**/api/operator/verifications/*/decision', async (route) => {
        await route.fetch()
        await route.abort()
      }, { times: 1 })
      for (const [i, [what, reason, status, code]] of presses.entries()) {
        await service.control('fault', { operation: 'decision', reply: problemReply(status, code) })
        await choose(page, locale, what, reason)
        await confirm(page, locale, what)
        await expect.poll(async () => (await keysSent(service, 'decision')).length).toBe(i + 1)
        await expect(dialog(page)).toHaveCount(0)
        await expect(reasonBox(page, locale)).toBeEnabled()
      }
      const [a, b, a2, a3, b2, c, a4, a5, a6, a7, fresh] = await keysSent(service, 'decision')
      expect([a2, a3, a4, a5, a6, a7]).toEqual([a, a, a, a, a, a])
      expect(b2).toBe(b)
      expect(new Set([a, b, c, fresh]).size).toBe(4)
    })

    test('another operator signing in from another tab takes over none of the kept presses', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      const sent = pressIds(page)
      await service.control('fault', { operation: 'decision', reply: problemReply(500, 'internal_error') })
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(dialog(page)).toHaveCount(0)
      await takeOver(page, locale)
      // This tab still holds the first operator's page. Its next try is refused, and shows who is signed in now.
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('operator')).toContainText('Test Reviewer B')
      await expect(reasonBox(page, locale)).toHaveValue('')
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(heading(page, t.rejectedStatus)).toBeVisible()
      expect(sent).toHaveLength(3)
      expect(sent[1]).toBe(sent[0])
      expect(sent[2]).not.toBe(sent[0])
    })

    test('a reason with a NUL character is refused by the screen and by the dashboard server', async ({ page, service }) => {
      const id = await openCase(page, locale, service, 'waiting')
      const reason = 'Checked\u0000 by desk'
      await reasonBox(page, locale).fill(reason)
      await panel(page).getByRole('button', { name: t.approve }).click()
      await expect(panel(page).getByText(t.hiddenCharacter)).toBeVisible()
      await expect(reasonBox(page, locale)).toBeFocused()
      await expect(dialog(page)).toHaveCount(0)
      await screen(page, locale)
      // Sent past the screen, straight to our own server.
      const answers = await page.evaluate(async ({ id, reason }) => {
        const session = await (await fetch('/api/operator/session')).json()
        const post = async (action: string, body: unknown) => {
          const response = await fetch(`/api/operator/verifications/${id}/${action}`, {
            method: 'POST', body: JSON.stringify(body),
            headers: { 'Content-Type': 'application/json', 'TG-CSRF-Token': session.data.csrf_token },
          })
          return [response.status, (await response.json()).problem?.code]
        }
        const press_id = 'p'.repeat(32)
        return [
          await post('decision', { decision: 'approve', reason, review_version: 1, press_id }),
          await post('decision', { decision: 'reject', reason, review_version: 1, press_id }),
          await post('block-evidence', { reason, press_id }),
        ]
      }, { id, reason })
      expect(answers).toEqual(Array(3).fill([422, 'reason_invalid']))
      expect((await service.log()).filter((r) => r.operation === 'decision' || r.operation === 'block')).toEqual([])
    })

    test('the confirmation: focus on its heading, tick required, Escape returns focus', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_gaps')
      await choose(page, locale, 'approve')
      await expect(dialog(page).getByRole('heading')).toBeFocused()
      await expect(dialog(page).getByRole('heading')).toHaveText(t.approveTitle)
      await expect(dialog(page)).toContainText(t.final)
      await expect(dialog(page)).toContainText(GOOD_REASON)
      await screen(page, locale)
      await confirmButton(page, locale, 'approve').click()
      await expect(dialog(page)).toContainText(t.tickMissing)
      await screen(page, locale)
      // The keyboard stays inside the dialog.
      for (let i = 0; i < 8; i++) {
        await page.keyboard.press('Tab')
        expect(await page.evaluate(() => !!document.activeElement?.closest('dialog') || document.activeElement === document.body)).toBe(true)
      }
      await page.keyboard.press('Escape')
      await expect(dialog(page)).toHaveCount(0)
      await expect(panel(page).getByRole('button', { name: t.approve })).toBeFocused()
      expect((await service.log()).filter((r) => r.operation === 'decision')).toEqual([])
    })

    test('no signals at all must be acknowledged', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_no_checks')
      await choose(page, locale, 'approve')
      await expect(dialog(page)).toContainText(t.tickNone)
      await screen(page, locale)
      await confirm(page, locale, 'approve')
      await expect(page.getByTestId('notice')).toContainText(t.approved)
    })

    test('saving, then approved: signals, possession and system decision unchanged', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_gaps')
      const before = await Promise.all(['possession', 'signals'].map(async (s) => (await page.getByTestId(s).innerText()).split('\n').filter((l) => !/review_|Why|原因/.test(l))))
      await service.control('fault', { operation: 'decision', delayMs: 2000 })
      await choose(page, locale, 'approve')
      await confirm(page, locale, 'approve')
      await expect(dialog(page).getByRole('button', { name: t.saving })).toBeDisabled()
      await expect(dialog(page).getByRole('button', { name: t.back })).toBeDisabled()
      await page.keyboard.press('Escape')
      await expect(dialog(page)).toBeVisible()
      await screen(page, locale)
      await expect(page.getByTestId('notice')).toContainText(t.approved)
      await expect(heading(page, t.approvedStatus)).toBeVisible()
      await expect(panel(page).getByRole('button')).toHaveCount(0)
      await expect(page.getByTestId('history').getByRole('listitem')).toHaveCount(2)
      const after = await Promise.all(['possession', 'signals'].map(async (s) => (await page.getByTestId(s).innerText()).split('\n').filter((l) => !/review_|Why|原因/.test(l))))
      expect(after).toEqual(before)
      await screen(page, locale)
      const sent = (await service.log()).filter((r) => r.operation === 'decision')
      expect(sent).toHaveLength(1)
      expect(Object.keys(sent[0]!.body).sort()).toEqual(['acknowledged_gaps', 'decision', 'reason', 'review_version'])
      expect(sent[0]!.body.acknowledged_gaps).toEqual(['sim_swap', 'network_number_mismatch'])
    })

    test('rejected', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await choose(page, locale, 'reject')
      await expect(dialog(page).getByRole('heading')).toHaveText(t.rejectTitle)
      await expect(dialog(page).getByRole('checkbox')).toHaveCount(0)
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.rejected)
      await expect(heading(page, t.rejectedStatus)).toBeVisible()
      await screen(page, locale)
    })

    test('failed, not saved: the reason is kept', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await service.control('fault', { operation: 'decision', reply: problemReply(503, 'service_unavailable') })
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.saveFailed)
      await expect(reasonBox(page, locale)).toHaveValue(GOOD_REASON)
      await screen(page, locale)
    })

    test('outcome unknown: the case is read again; the same press keeps its key', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      // The first answer is lost before anything was saved.
      await service.control('fault', { operation: 'decision', reply: { status: 500, body: problemReply(500, 'internal_error').body } })
      await choose(page, locale, 'reject')
      const reads = await caseReads(service)
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.unknown)
      // The notice comes first. Wait for the read to arrive and be shown, and see that it was the only one.
      await expect.poll(() => caseReads(service)).toBe(reads + 1)
      await expect(dialog(page)).toHaveCount(0)
      await expect(reasonBox(page, locale)).toBeEnabled()
      expect(await caseReads(service)).toBe(reads + 1)
      await screen(page, locale)
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(heading(page, t.rejectedStatus)).toBeVisible()
      // One read on opening and one after each answer, with nothing extra before the second try.
      await expect.poll(() => readsAndWrites(service)).toEqual(['case', 'decision', 'case', 'decision', 'case'])
      const keys = await keysSent(service, 'decision')
      expect(keys).toHaveLength(2)
      expect(new Set(keys).size).toBe(1)
    })

    test('outcome unknown: nothing can be tried while the case is being read', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await service.control('fault', { operation: 'decision', reply: problemReply(500, 'internal_error') })
      await choose(page, locale, 'reject')
      const read = await holdReads(page)
      await confirm(page, locale, 'reject')
      await read.arrived
      await expect(dialog(page).getByRole('button', { name: t.saving })).toBeDisabled()
      await expect(dialog(page).getByRole('button', { name: t.back })).toBeDisabled()
      await page.keyboard.press('Escape')
      await expect(dialog(page)).toBeVisible()
      await expect(reasonBox(page, locale)).toBeDisabled()
      await expect(dialog(page).getByRole('status')).toContainText(t.reading)
      await expect(page.getByTestId('notice')).toContainText(t.reading)
      await expect(page.getByTestId('notice')).not.toContainText(t.readAgain)
      read.release()
      await expect(dialog(page)).toHaveCount(0)
      await expect(page.getByTestId('notice')).toContainText(t.readAgain)
      await expect(panel(page).getByRole('button', { name: t.reject })).toBeFocused()
      await screen(page, locale)
    })

    test('outcome unknown and the second read fails: no other try until the case has been read', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await service.control('fault', { operation: 'decision', reply: problemReply(500, 'internal_error') })
      await service.control('fault', { operation: 'case', reply: problemReply(503, 'service_unavailable') })
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(page.getByText(t.loadFailed)).toBeVisible()
      await expect(dialog(page)).toHaveCount(0)
      await expect(reasonBox(page, locale)).toBeDisabled()
      await expect(panel(page).getByRole('button', { name: t.approve })).toBeDisabled()
      await expect(panel(page).getByRole('button', { name: t.reject })).toBeDisabled()
      await expect(page.getByTestId('notice')).toContainText(t.notRead)
      await expect(page.getByTestId('notice')).toBeFocused()
      await screen(page, locale)
      await button(page, t.tryAgain).click()
      await expect(reasonBox(page, locale)).toBeEnabled()
      await expect(page.getByTestId('notice')).toContainText(t.readAgain)
      await expect(page.getByTestId('notice')).toBeFocused()
    })

    test('a changed decision or reason gets a new idempotency key', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await service.control('fault', { operation: 'decision', reply: problemReply(500, 'internal_error'), times: 3 })
      const other = `${GOOD_REASON} again`
      for (const [tries, reason] of [GOOD_REASON, GOOD_REASON, other].entries()) {
        await choose(page, locale, 'reject', reason)
        await confirm(page, locale, 'reject')
        await expect.poll(async () => (await readsAndWrites(service)).length).toBe(3 + 2 * tries)
        await expect(dialog(page)).toHaveCount(0)
      }
      await choose(page, locale, 'approve', other)
      await confirm(page, locale, 'approve')
      await expect(heading(page, t.approvedStatus)).toBeVisible()
      const [first, repeat, newReason, newChoice] = await keysSent(service, 'decision')
      expect(repeat).toBe(first)
      expect(new Set([first, newReason, newChoice]).size).toBe(3)
    })

    test('outcome unknown when it was in fact saved: the reload shows the decision', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await service.control('fault', { operation: 'decision', after: true, reply: { status: 500, body: null } })
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.unknown)
      await expect(heading(page, t.rejectedStatus)).toBeVisible()
    })

    for (const [name, kind, text] of [
      ['the queue was full', 'queue_full', t.queueWasFull],
      ['denied automatically: SIM swap', 'denied_sim_swap', t.autoSim],
      ['denied automatically: number not proven', 'unproven', t.autoUnproven],
    ] as const) {
      test(`not in review: ${name}`, async ({ page, service }) => {
        await openCase(page, locale, service, kind)
        await expect(panel(page)).toContainText(text)
        await expect(panel(page).getByRole('heading')).toHaveText(t.decisionHeading)
        await expect(panel(page).getByRole('button')).toHaveCount(0)
        await expect(panel(page).getByRole('textbox')).toHaveCount(0)
        if (kind !== 'denied_sim_swap' && kind !== 'queue_full') await expect(panel(page)).toContainText(t.unproven)
        await screen(page, locale)
      })
    }

    for (const [name, status, code, text] of [
      ['number not proven (the server’s last guard)', 409, 'possession_not_proven', t.unproven],
      ['page security check failed', 403, 'csrf_failed', t.csrf],
      ['permission removed meanwhile', 403, 'forbidden', t.permissionGone],
      ['results changed since opening', 409, 'review_version_conflict', t.changed],
      ['no longer reviewable', 409, 'review_not_pending', t.notPending],
    ] as const) {
      test(name, async ({ page, service }) => {
        await openCase(page, locale, service, 'waiting')
        await service.control('fault', { operation: 'decision', reply: problemReply(status, code) })
        await choose(page, locale, 'approve')
        await confirm(page, locale, 'approve')
        await expect(page.getByTestId('notice')).toContainText(text)
        await expect(dialog(page)).toHaveCount(0)
        await screen(page, locale)
        if (code === 'review_version_conflict') {
          await expect(reasonBox(page, locale)).toHaveValue(GOOD_REASON)
          await panel(page).getByRole('button', { name: t.approve }).click()
          await expect(dialog(page).getByRole('checkbox')).not.toBeChecked()
        }
      })
    }

    for (const [name, status, code, text] of [
      ['the service refuses the reason', 422, 'reason_invalid', t.refusedReason],
      ['the service says a reason is required', 422, 'reason_required', t.needReason],
      ['the service wants the acknowledgement', 422, 'acknowledgement_required', t.tickMissing],
      ['the service says it is your own case', 403, 'self_review_forbidden', t.ownCase],
      ['too many requests', 429, 'rate_limited', t.saveFailed],
    ] as const) {
      test(name, async ({ page, service }) => {
        await openCase(page, locale, service, 'waiting')
        const extra = status === 429 ? { limit_scope: 'tenant', retry_after_seconds: 30 } : {}
        await service.control('fault', { operation: 'decision', reply: problemReply(status, code, extra) })
        await choose(page, locale, 'reject')
        await confirm(page, locale, 'reject')
        await expect(dialog(page)).toHaveCount(0)
        await expect(panel(page).or(page.getByTestId('notice')).filter({ hasText: text }).first()).toBeVisible()
        await screen(page, locale)
      })
    }

    test('the service asks for a fresh sign-in at the moment of saving', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await service.control('fault', { operation: 'decision', reply: problemReply(401, 'reauth_required') })
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(panel(page)).toContainText(t.lapsed)
      await expect(panel(page).getByRole('textbox')).toHaveCount(0)
      await expect(page.getByTestId('operator')).toBeVisible()
      await screen(page, locale)
    })

    test('connection lost: nothing is assumed, and another try waits for the case to be read again', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await page.route('**/api/operator/verifications/**', (route) => route.abort('internetdisconnected'))
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.notRead)
      await expect(page.getByText(t.loadFailed)).toBeVisible()
      await expect(panel(page).getByRole('button', { name: t.reject })).toBeDisabled()
      await screen(page, locale)
      await page.unroute('**/api/operator/verifications/**')
      await button(page, t.tryAgain).click()
      await expect(panel(page).getByRole('button', { name: t.reject })).toBeEnabled()
    })

    test('two people decide at once: one wins, the other is told who, what and when', async ({ page, browser, service, baseURL }) => {
      const id = await openCase(page, locale, service, 'waiting', 'reviewer_a')
      const other = await another(browser, baseURL!, locale, 'reviewer_b', `/${id}`)
      await choose(page, locale, 'approve')
      await choose(other.page, locale, 'approve', 'Checked with the service desk')
      await dialog(page).getByRole('checkbox').check()
      await dialog(other.page).getByRole('checkbox').check()
      await Promise.all([confirmButton(page, locale, 'approve').click(), confirmButton(other.page, locale, 'approve').click()])
      await expectOneWinner(service, id, page, other.page, ['approve', 'approve'])
      await other.context.close()
    })

    for (const [first, second] of [['approve', 'reject'], ['reject', 'approve']] as const) {
      test(`${first} against ${second} at the same time`, async ({ page, browser, service, baseURL }) => {
        const id = await openCase(page, locale, service, 'waiting', 'reviewer_a')
        const other = await another(browser, baseURL!, locale, 'reviewer_b', `/${id}`)
        await choose(page, locale, first)
        await choose(other.page, locale, second)
        for (const [p, what] of [[page, first], [other.page, second]] as const) {
          if (what === 'approve') await dialog(p).getByRole('checkbox').check()
        }
        await Promise.all([confirmButton(page, locale, first).click(), confirmButton(other.page, locale, second).click()])
        await expectOneWinner(service, id, page, other.page, [first, second])
        await screen(page, locale)
        await screen(other.page, locale)
        await other.context.close()
      })
    }

    async function expectOneWinner(
      service: import('./dashboard-helpers.ts').Service,
      id: string,
      a: import('@playwright/test').Page,
      b: import('@playwright/test').Page,
      choices: ['approve' | 'reject', 'approve' | 'reject'],
    ) {
      const notices = [a.getByTestId('notice'), b.getByTestId('notice')]
      for (const n of notices) await expect(n).toBeVisible()
      const records = await service.control<{ id: string; status: string; history: { decision: string; by?: string }[] }[]>('records')
      const record = records.find((r) => r.id === id)!
      const decided = record.history.filter((h) => h.decision === 'approved' || h.decision === 'rejected')
      expect(decided).toHaveLength(1)
      const winner = decided[0]!.by === 'Test Reviewer A' ? 0 : 1
      const loser = 1 - winner
      const pages = [a, b]
      await expect(notices[winner]!).toContainText(choices[winner] === 'approve' ? t.approved : t.rejected)
      await expect(notices[loser]!).toContainText(t.already(decided[0]!.by!, choices[winner]!))
      const status = choices[winner] === 'approve' ? t.approvedStatus : t.rejectedStatus
      for (const p of pages) await expect(heading(p, status)).toBeVisible()
      await expect(decision(pages[loser]!).getByRole('button')).toHaveCount(0)
    }
  })

  test.describe(`${locale}: D2 block evidence`, () => {
    const block = (page: Parameters<typeof decision>[0]) => page.getByTestId('block')
    async function ask(page: Parameters<typeof decision>[0], reason = GOOD_REASON) {
      await block(page).getByRole('button', { name: t.block }).click()
      await expect(dialog(page).getByRole('heading')).toHaveText(t.blockTitle)
      await dialog(page).getByLabel(t.reason).fill(reason)
    }
    const press = (page: Parameters<typeof decision>[0]) => dialog(page).getByRole('button', { name: t.blockConfirm, exact: true }).click()

    test('available, a bad reason, saving, then blocked and not used', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved_issued')
      await expect(block(page).getByRole('button', { name: t.block })).toBeVisible()
      await ask(page, 'no')
      await press(page)
      await expect(dialog(page).getByText(t.badReason)).toBeVisible()
      await screen(page, locale)
      await dialog(page).getByLabel(t.reason).fill(GOOD_REASON)
      await service.control('fault', { operation: 'block', delayMs: 1500 })
      await press(page)
      await expect(dialog(page).getByRole('button', { name: t.saving })).toBeDisabled()
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      const blockedAt = (await shownCase(page)).evidence.blocked_at!
      await expect(block(page)).toContainText(await timeText(page, locale, t.blocked, blockedAt))
      await expect(block(page).getByRole('button')).toHaveCount(0)
      await expect(heading(page, t.approvedStatus)).toBeVisible()
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      await expectEvidence(page, locale, t.blockedAt)
      await screen(page, locale)
    })

    test('blocked, but already used', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved_consumed')
      await ask(page)
      await press(page)
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      const used = (await shownCase(page)).evidence.consumed_at!
      await expect(block(page)).toContainText(await timeText(page, locale, t.blockedUsed, used))
      await screen(page, locale)
    })

    test('already blocked: no button', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved_blocked')
      await expectEvidence(page, locale, t.blockedAt)
      await expect(block(page).getByRole('button')).toHaveCount(0)
      await screen(page, locale)
    })

    test('never approved: the server says so and the case reloads', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved')
      await service.control('fault', { operation: 'block', reply: problemReply(409, 'invalid_state') })
      await ask(page)
      await press(page)
      await expect(block(page)).toContainText(t.neverApproved)
      await screen(page, locale)
    })

    for (const [name, reply, text] of [
      ['failed', problemReply(503, 'service_unavailable'), t.saveFailed],
      ['outcome unknown', problemReply(500, 'internal_error'), t.unknown],
    ] as const) {
      test(name, async ({ page, service }) => {
        await openCase(page, locale, service, 'approved')
        await service.control('fault', { operation: 'block', reply })
        await ask(page)
        await press(page)
        await expect(block(page)).toContainText(text)
        await screen(page, locale)
      })
    }

    test('block outcome unknown: not again until the case has been read; keys', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved')
      await service.control('fault', { operation: 'block', reply: problemReply(500, 'internal_error'), times: 2 })
      const opener = block(page).getByRole('button', { name: t.block })
      await ask(page)
      const read = await holdReads(page)
      await service.control('fault', { operation: 'case', reply: problemReply(503, 'service_unavailable') })
      await press(page)
      await read.arrived
      await expect(dialog(page).getByRole('button', { name: t.saving })).toBeDisabled()
      await page.keyboard.press('Escape')
      await expect(dialog(page)).toBeVisible()
      await expect(dialog(page).getByRole('status')).toContainText(t.reading)
      await expect(block(page)).not.toContainText(t.readAgain)
      read.release()
      await expect(page.getByText(t.loadFailed)).toBeVisible()
      await expect(dialog(page)).toHaveCount(0)
      await expect(opener).toBeDisabled()
      await expect(block(page)).toContainText(t.notRead)
      await expect(block(page).locator('[tabindex="-1"]')).toBeFocused()
      await screen(page, locale)
      await button(page, t.tryAgain).click()
      await expect(opener).toBeEnabled()
      await expect(block(page)).toContainText(t.readAgain)
      // The same reason again keeps its key; another reason gets a new one.
      await ask(page)
      await press(page)
      await expect.poll(async () => (await keysSent(service, 'block')).length).toBe(2)
      await expect(dialog(page)).toHaveCount(0)
      await opener.click()
      await dialog(page).getByLabel(t.reason).fill(`${GOOD_REASON} again`)
      await press(page)
      await expect(opener).toHaveCount(0)
      const [first, repeat, changed] = await keysSent(service, 'block')
      expect(repeat).toBe(first)
      expect(changed).not.toBe(first)
    })

    test('each unanswered block keeps its own key, whatever is pressed in between', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved')
      const other = `${GOOD_REASON} again`
      const presses = [
        [GOOD_REASON, 500, 'internal_error'], // A, and its answer is lost on the way back
        [other, 500, 'internal_error'], // B
        [GOOD_REASON, 429, 'rate_limited'], // A
        [GOOD_REASON, 503, 'service_unavailable'], // A
        [other, 409, 'idempotency_in_progress'], // B
        [GOOD_REASON, 403, 'forbidden'], // A: refused before the key is looked at
        [GOOD_REASON, 404, 'not_found'], // A
        [GOOD_REASON, 403, 'csrf_failed'], // A
        [GOOD_REASON, 422, 'idempotency_mismatch'], // A is answered for good
        [GOOD_REASON, 500, 'internal_error'], // the same content is now a new request
      ] as const
      await page.route('**/api/operator/verifications/*/block-evidence', async (route) => {
        await route.fetch()
        await route.abort()
      }, { times: 1 })
      for (const [i, [reason, status, code]] of presses.entries()) {
        await service.control('fault', { operation: 'block', reply: problemReply(status, code) })
        await ask(page, reason)
        await press(page)
        await expect.poll(async () => (await keysSent(service, 'block')).length).toBe(i + 1)
        await expect(dialog(page)).toHaveCount(0)
        await expect(block(page).getByRole('button', { name: t.block })).toBeEnabled()
      }
      const [a, b, a2, a3, b2, a4, a5, a6, a7, fresh] = await keysSent(service, 'block')
      expect([a2, a3, a4, a5, a6, a7]).toEqual([a, a, a, a, a, a])
      expect(b2).toBe(b)
      expect(new Set([a, b, fresh]).size).toBe(3)
    })

    test('another operator signing in from another tab takes over none of the kept blocks', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved')
      const sent = pressIds(page)
      await service.control('fault', { operation: 'block', reply: problemReply(500, 'internal_error') })
      await ask(page)
      await press(page)
      await expect(dialog(page)).toHaveCount(0)
      await takeOver(page, locale)
      await ask(page)
      await press(page)
      await expect(page.getByTestId('operator')).toContainText('Test Reviewer B')
      await ask(page)
      await press(page)
      await expect(block(page).getByRole('button')).toHaveCount(0)
      expect(sent).toHaveLength(3)
      expect(sent[1]).toBe(sent[0])
      expect(sent[2]).not.toBe(sent[0])
    })

    test('a reason with a NUL character is refused before anything is sent', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved')
      await ask(page, 'Checked\u0000 by desk')
      await press(page)
      await expect(dialog(page).getByText(t.hiddenCharacter)).toBeVisible()
      await screen(page, locale)
      expect((await service.log()).filter((r) => r.operation === 'block')).toEqual([])
    })

    test('the service says a reason is required: the field is marked', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved')
      await service.control('fault', { operation: 'block', reply: problemReply(422, 'reason_required') })
      await ask(page)
      await press(page)
      await expect(dialog(page).getByText(t.needReason)).toBeVisible()
      await expect(dialog(page).getByLabel(t.reason)).toHaveAttribute('aria-invalid', 'true')
      await expect(dialog(page).getByLabel(t.reason)).toHaveValue(GOOD_REASON)
      await expect(block(page)).not.toContainText(t.saveFailed)
      await screen(page, locale)
    })

    test('a fresh sign-in is needed to block', async ({ page, service }) => {
      await page.clock.install()
      await openCase(page, locale, service, 'approved')
      await service.control('advance', { seconds: 5 * 60 + 1 })
      await page.clock.fastForward((5 * 60 + 1) * 1000)
      await expect(block(page).getByRole('button', { name: t.blockSignIn })).toBeVisible()
      await screen(page, locale)
    })

    test('a view-only operator has no button', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved', 'viewer')
      await expect(page.getByTestId('evidence')).toBeVisible()
      await expect(block(page).getByRole('button')).toHaveCount(0)
      await screen(page, locale)
    })
  })
}
