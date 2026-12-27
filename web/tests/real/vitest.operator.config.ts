import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vitest/config'

/** Direct calls to the real phase 3 operator routes. `pnpm exec vitest run -c tests/real/vitest.operator.config.ts` */
export default defineConfig({
  root: fileURLToPath(new URL('../..', import.meta.url)),
  test: { include: ['tests/real/operator.test.ts'], testTimeout: 90_000, hookTimeout: 90_000, fileParallelism: false },
})
