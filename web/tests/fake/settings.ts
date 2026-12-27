export const FAKE_PORT = 4310
/** Not a secret: it only opens the fake service in these tests. */
export const FAKE_KEY = 'fake-service-key-for-tests-only'
export const APP = { api: 3310, standin: 3311, down: 3312 } as const
