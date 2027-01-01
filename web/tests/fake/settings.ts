/**
 * Test ports, from one base so that two runs on a shared computer can be kept apart:
 * `TG_TEST_PORTS=4200 pnpm test:e2e`. The verification screens use base (fake) and base+1 to +3 (app), the
 * real-service screens base+4, the leak test base+5 (app), the dashboard tests base+10.. (fake) and base+20..
 * (app), the address tests base+30.. (app).
 */
export const PORT_BASE = Number(process.env['TG_TEST_PORTS'] || 3610)
export const FAKE_PORT = PORT_BASE
/** Not a secret: it only opens the fake service in these tests. */
export const FAKE_KEY = 'fake-service-key-for-tests-only'
export const APP = { api: PORT_BASE + 1, standin: PORT_BASE + 2, down: PORT_BASE + 3, logged: PORT_BASE + 5 } as const

/** The browser's time zone in the tests. TG_TEST_ZONE moves it, to run them on either side of midnight. */
export const ZONE = process.env['TG_TEST_ZONE'] || 'Asia/Taipei'
