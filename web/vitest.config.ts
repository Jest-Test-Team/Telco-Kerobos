import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vitest/config'

export default defineConfig({
  test: { include: ['tests/unit/**/*.test.ts'] },
  resolve: { alias: { 'server-only': fileURLToPath(new URL('tests/unit/empty.ts', import.meta.url)) } },
})
