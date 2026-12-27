'use client'

import { Banner } from '@/components/Banner'
import './globals.css'

export default function GlobalError({ reset }: { reset: () => void }) {
  return (
    <html lang="en">
      <body>
        <Banner>Demo: simulated network. All providers are simulated. <span lang="zh-Hant-TW">示範：所有服務供應商均為模擬。</span></Banner>
        <main className="mx-auto max-w-md p-4">
          <h1>Something went wrong <span lang="zh-Hant-TW">發生錯誤</span></h1>
          <button type="button" className="btn-primary mt-4" onClick={reset}>Try again <span lang="zh-Hant-TW" className="ml-2">重試</span></button>
        </main>
      </body>
    </html>
  )
}
