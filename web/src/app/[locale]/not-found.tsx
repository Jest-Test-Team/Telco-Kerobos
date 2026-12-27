'use client'

import { useLocale } from 'next-intl'

export default function NotFound() {
  const zh = useLocale() === 'zh-Hant-TW'
  return (
    <>
      <h1>{zh ? '找不到此頁面' : 'Page not found'}</h1>
      <p className="mt-4">
        <a className="btn-link" href={zh ? '/zh-Hant-TW/verify' : '/en/verify'}>{zh ? '驗證您的手機門號' : 'Verify your phone number'}</a>
      </p>
    </>
  )
}
