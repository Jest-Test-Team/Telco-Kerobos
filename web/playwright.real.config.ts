import { defineConfig, devices } from '@playwright/test'
import { PORT_BASE } from './tests/fake/settings.ts'
import { realService } from './tests/real/settings.ts'

const { url, key } = realService()
const port = PORT_BASE + 4
/**
 * With TG_REAL_CONTRACT set (the contract of the service's own commit), the app reaches the service through
 * tests/real/proxy.ts, which checks every answer. The dashboard tests need it, and the settings of
 * tests/real/operator.ts. TG_REAL_WEB_LOG: a file for the web server's output, which they read for personal data.
 */
const proxyPort = PORT_BASE + 6
const checked = !!process.env['TG_REAL_CONTRACT']
const webLog = process.env['TG_REAL_WEB_LOG']

/**
 * The screens against the real phase 1 service. Run `pnpm build` first, with the service running.
 * Every test has its own browser context, so its own session, and says it comes from its own address
 * (the app is told to believe `x-forwarded-for`, as it would behind a proxy), so tests do not use up
 * each other's limits.
 */
export default defineConfig({
  testDir: 'tests/real',
  testMatch: '*.spec.ts',
  // Without those settings, only the verification screens: the dashboard tests cannot start.
  testIgnore: checked ? [] : ['dashboard.spec.ts'],
  outputDir: 'test-results/real',
  workers: 1,
  forbidOnly: true,
  retries: 0,
  timeout: 200_000,
  reporter: [['list']],
  use: { ...devices['Desktop Chrome'], baseURL: `http://127.0.0.1:${port}`, timezoneId: 'Asia/Taipei', trace: 'off' },
  webServer: [
    ...(checked
      ? [{ command: `node tests/real/proxy.ts ${proxyPort}`, url: `http://127.0.0.1:${proxyPort}/__proxy/log`, reuseExistingServer: false }]
      : []),
    {
      command: `exec node --require ./preload/peer.cjs node_modules/next/dist/bin/next start -H 127.0.0.1 -p ${port}${webLog ? ' > "$TG_REAL_WEB_LOG" 2>&1' : ''}`,
      url: `http://127.0.0.1:${port}/en/verify`,
      env: {
        NEXT_TELEMETRY_DISABLED: '1', TELCOGUARD_BACKEND: 'api', TELCOGUARD_API_KEY: key,
        TELCOGUARD_API_URL: checked ? `http://127.0.0.1:${proxyPort}` : url,
        TELCOGUARD_CLIENT_IP_HEADER: 'x-forwarded-for',
      },
      reuseExistingServer: false,
    },
  ],
})
