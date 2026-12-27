import { defineConfig, devices } from '@playwright/test'
import { PORT_OFFSET } from './tests/fake/settings.ts'
import { realService } from './tests/real/settings.ts'

const { url, key } = realService()
const port = 3320 + PORT_OFFSET

/**
 * The screens against the real phase 1 service. Run `pnpm build` first, with the service running.
 * Every test has its own browser context, so its own session, and says it comes from its own address
 * (the app is told to believe `x-forwarded-for`, as it would behind a proxy), so tests do not use up
 * each other's limits.
 */
export default defineConfig({
  testDir: 'tests/real',
  testMatch: '*.spec.ts',
  outputDir: 'test-results/real',
  workers: 1,
  forbidOnly: true,
  retries: 0,
  timeout: 200_000,
  reporter: [['list']],
  use: { ...devices['Desktop Chrome'], baseURL: `http://127.0.0.1:${port}`, timezoneId: 'Asia/Taipei', trace: 'off' },
  webServer: {
    command: `node node_modules/next/dist/bin/next start -H 127.0.0.1 -p ${port}`,
    url: `http://127.0.0.1:${port}/en/verify`,
    env: {
      NEXT_TELEMETRY_DISABLED: '1', TELCOGUARD_BACKEND: 'api', TELCOGUARD_API_URL: url, TELCOGUARD_API_KEY: key,
      TELCOGUARD_CLIENT_IP_HEADER: 'x-forwarded-for',
    },
    reuseExistingServer: false,
  },
})
