import { describe, expect, test } from 'vitest'
import { supportReference } from '../../src/server/standin/reference'

describe('support references', () => {
  const made = Array.from({ length: 100_000 }, supportReference)

  test('every one is TG- and 6 to 12 digits or capital letters', () => {
    expect(made.filter((r) => !/^TG-[0-9A-Z]{6,12}$/.test(r))).toEqual([])
  })

  test('none has more than 5 digits in a row', () => {
    expect(made.filter((r) => /\d{6}/.test(r))).toEqual([])
  })

  test('they do not repeat', () => {
    expect(new Set(made).size).toBe(made.length)
  })
})
