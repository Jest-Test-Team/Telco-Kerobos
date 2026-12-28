/** D2: signals, evidence, page states and decision history, in both languages. */
import { LOCALES, TEXT, button, decision, expect, heading, openCase, problemReply, screen, signIn, test } from './dashboard-helpers.ts'

for (const locale of LOCALES) {
  const t = TEXT[locale]
  test.describe(`${locale}: D2 signals`, () => {
    for (const [kind, sim, network] of [
      ['verified_valid', 'not_detected', 'not_detected'],
      ['waiting_gaps', 'unavailable', 'not_checked'],
      ['waiting_mismatch', 'not_detected', 'detected'],
      ['denied_sim_swap', 'detected', 'not_checked'],
    ] as const) {
      test(`${sim} and ${network}`, async ({ page, service }) => {
        await openCase(page, locale, service, kind)
        const label = { detected: t.detected, not_detected: t.notDetected, not_checked: t.notChecked, unavailable: t.providerUnavailable }
        for (const [name, state] of [['sim_swap', sim], ['network_number_mismatch', network]] as const) {
          const row = page.getByTestId(`signal-${name}`)
          await expect(row).toHaveAttribute('data-state', state)
          await expect(row).toContainText(label[state])
          // Only a reported risk has the warning style; no answer and not checked are plainly not results.
          await expect(row).toHaveClass(state === 'detected' ? /warning/ : state === 'not_detected' ? /border-slate-300/ : /unknown/)
          await expect(row.getByText(t.notClean)).toHaveCount(state === 'not_checked' || state === 'unavailable' ? 1 : 0)
          const colour = await row.evaluate((node) => getComputedStyle(node).backgroundColor + getComputedStyle(node).color)
          expect(colour).not.toMatch(/green|rgb\(22, 101, 52\)/)
        }
        await screen(page, locale)
      })
    }

    test('an earlier detection denied it, while this check gave no answer', async ({ page, service }) => {
      await openCase(page, locale, service, 'denied_earlier_sim')
      await expect(page.getByTestId('signal-sim_swap')).toContainText(t.providerUnavailable)
      await expect(page.getByTestId('signals')).toContainText(t.earlier)
      await expect(decision(page)).toContainText(t.autoSim)
      await screen(page, locale)
    })

    test('no signals returned is never "no risk"', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting_no_checks')
      await expect(page.getByTestId('signals')).toContainText(t.noChecks)
      await screen(page, locale)
    })
  })

  test.describe(`${locale}: D2 evidence`, () => {
    const e = t.evidence
    for (const [kind, lines] of [
      ['in_progress', [e.in_progress]],
      ['waiting', [e.awaiting_review]],
      ['rejected', [e.rejected_by_review]],
      ['unproven', [e.decision_not_allow]],
      ['verified_not_requested', [e.until]],
      ['verified_never_requested', [e.never]],
      ['verified_valid', [e.valid, 'routekit', 'tg-hybrid-1']],
      ['verified_expired', [e.expired]],
      ['verified_consumed', [e.expired, e.used]],
      ['approved_blocked', [e.blocked, 'tg-hybrid-1']],
    ] as const) {
      test(`evidence: ${kind}`, async ({ page, service }) => {
        await openCase(page, locale, service, kind)
        for (const line of lines) await expect(page.getByTestId('evidence')).toContainText(line)
        await screen(page, locale)
      })
    }
  })

  test.describe(`${locale}: D2 page and history`, () => {
    test('loading, then a failed load, then try again', async ({ page, service }) => {
      const [id] = await service.seed('waiting')
      await service.control('fault', { operation: 'case', delayMs: 2500, reply: problemReply(503, 'service_unavailable') })
      await signIn(page, locale, 'reviewer_a', `/${id}`)
      await expect(page.getByRole('status').filter({ hasText: /Loading|載入/ })).toBeVisible()
      await screen(page, locale)
      await expect(page.getByText(t.loadFailed)).toBeVisible()
      await screen(page, locale)
      await button(page, t.tryAgain).click()
      await expect(page.getByTestId('decision')).toBeVisible()
    })

    for (const [name, path, message, status] of [
      ['not found', `/vrf_${'0'.repeat(32)}`, t.notFound, 404],
      ['not allowed', `/vrf_${'1'.repeat(32)}`, t.forbidden, 403],
      ['an address that is no page', '/settings', t.notFound, 0],
    ] as const) {
      test(name, async ({ page, service }) => {
        if (status === 403) await service.control('fault', { operation: 'case', reply: problemReply(403, 'forbidden') })
        await signIn(page, locale)
        await page.goto(`/${locale}/dashboard${path}`)
        await expect(heading(page, message)).toBeVisible()
        await screen(page, locale)
      })
    }

    test('still in progress', async ({ page, service }) => {
      await openCase(page, locale, service, 'in_progress')
      await expect(heading(page, t.inProgress)).toBeVisible()
      await expect(page.locator('article')).toContainText(t.notYet)
      await screen(page, locale)
    })

    test('waiting: only the system entry', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await expect(page.getByTestId('history').getByRole('listitem')).toHaveCount(1)
      await expect(page.getByTestId('history')).toContainText(t.sentToReview)
      await screen(page, locale)
    })

    test('decided: newest first, with who, why and the gaps acknowledged', async ({ page, service }) => {
      await openCase(page, locale, service, 'approved')
      await expect(heading(page, t.approvedStatus)).toBeVisible()
      const entries = page.getByTestId('history').getByRole('listitem')
      await expect(entries).toHaveCount(2)
      await expect(entries.nth(0)).toContainText('Test Reviewer A')
      await expect(entries.nth(0)).toContainText('Customer details confirmed by the branch')
      await expect(entries.nth(0)).toContainText(t.gapsHistory)
      await expect(entries.nth(1)).toContainText(t.sentToReview)
      await screen(page, locale)
    })

    for (const [kind, status, line] of [
      ['rejected', t.rejectedStatus, '客戶已由客服確認不符'],
      ['expired_review', t.reviewExpired, t.closedNotReviewed],
      ['closed_sim_swap', t.closedSim, t.closedSimHistory],
      ['approved_blocked', t.approvedStatus, 'Approved against the wrong request'],
      ['approved_reason_gone', t.approvedStatus, t.reasonGone],
    ] as const) {
      test(`history: ${kind}`, async ({ page, service }) => {
        await openCase(page, locale, service, kind)
        await expect(page.getByTestId('case-status')).toHaveText(status)
        await expect(page.getByTestId('history')).toContainText(line)
        if (kind === 'approved_reason_gone') await expect(page.getByTestId('history')).toContainText('Former Test Reviewer')
        if (kind === 'approved_blocked') {
          await expect(page.getByTestId('blocked-tag')).toContainText(t.blockedTag)
          await expect(page.getByTestId('history')).toContainText('Test Reviewer B')
        }
        await screen(page, locale)
      })
    }

    // The service leaves the history out exactly when no review was required: that is not a failed load.
    for (const kind of ['verified_valid', 'queue_full', 'denied_sim_swap', 'unproven', 'in_progress']) {
      test(`never needed review: ${kind}`, async ({ page, service }) => {
        await openCase(page, locale, service, kind)
        const history = page.getByTestId('history')
        await expect(history).toContainText(t.noReview)
        await expect(history).not.toContainText(t.historyFailed)
        await expect(history.getByRole('button')).toHaveCount(0)
        for (const name of [t.approve, t.reject, t.block]) await expect(page.getByRole('button', { name })).toHaveCount(0)
        await screen(page, locale)
      })
    }

    // In every other state a missing history is a failed load, and nothing can be done until it has been read.
    for (const [kind, then] of [
      ['waiting', [t.approve, t.reject]],
      ['approved', [t.block]],
      ['rejected', []],
      ['expired_review', []],
      ['closed_sim_swap', []],
    ] as const) {
      test(`history failed to load: ${kind}`, async ({ page, service }) => {
        await service.control('fault', { operation: 'case', drop: ['review.history'] })
        await openCase(page, locale, service, kind)
        const history = page.getByTestId('history')
        await expect(history).toContainText(t.historyFailed)
        await expect(history).not.toContainText(t.noReview)
        await expect(decision(page).getByRole('button')).toHaveCount(0)
        for (const name of [t.approve, t.reject, t.block]) await expect(page.getByRole('button', { name })).toHaveCount(0)
        await screen(page, locale)
        await history.getByRole('button', { name: t.tryAgain }).click()
        await expect(history.getByRole('listitem').first()).toBeVisible()
        await expect(history).not.toContainText(t.historyFailed)
        for (const name of then) await expect(page.getByRole('button', { name })).toBeVisible()
      })
    }
  })
}
