/** Added to every port here, so another checkout can test on the same computer at the same time. */
export const PORT_OFFSET = Number(process.env['TG_PORT_OFFSET'] ?? 0)
export const FAKE_PORT = 4310 + PORT_OFFSET
/** Not a secret: it only opens the fake service in these tests. */
export const FAKE_KEY = 'fake-service-key-for-tests-only'
export const APP = { api: 3310 + PORT_OFFSET, standin: 3311 + PORT_OFFSET, down: 3312 + PORT_OFFSET } as const
