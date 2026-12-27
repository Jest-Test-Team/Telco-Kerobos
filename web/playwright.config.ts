import { defineConfig, devices } from '@playwright/test'
import { APP, FAKE_KEY, FAKE_PORT } from './tests/fake/settings.ts'

const fake = `http://127.0.0.1:${FAKE_PORT}`
const app = (port: number, env: Record<string, string>) => ({
  command: `node node_modules/next/dist/bin/next start -H 127.0.0.1 -p ${port}`,
  url: `http://127.0.0.1:${port}/en/verify`,
  env: { NEXT_TELEMETRY_DISABLED: '1', TELCOGUARD_API_URL: '', TELCOGUARD_API_KEY: '', ...env },
  reuseExistingServer: false,
})

/** Run `pnpm build` first. One worker: the fake service's controls and clock are shared. */
export default defineConfig({
  testDir: 'tests/e2e',
  workers: 1,
  forbidOnly: true,
  retries: 0,
  reporter: [['list']],
  use: { ...devices['Desktop Chrome'], baseURL: `http://127.0.0.1:${APP.api}`, timezoneId: 'Asia/Taipei', trace: 'retain-on-failure' },
  webServer: [
    { command: 'node tests/fake/server.ts', port: FAKE_PORT, reuseExistingServer: false },
    app(APP.api, { TELCOGUARD_BACKEND: 'api', TELCOGUARD_API_URL: fake, TELCOGUARD_API_KEY: FAKE_KEY }),
    app(APP.standin, { TELCOGUARD_BACKEND: 'standin' }),
    // A real service that is configured but not there.
    app(APP.down, { TELCOGUARD_BACKEND: 'api', TELCOGUARD_API_URL: 'http://127.0.0.1:9', TELCOGUARD_API_KEY: FAKE_KEY }),
  ],
})
