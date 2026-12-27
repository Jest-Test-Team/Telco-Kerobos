'use client'

import { useTranslations } from 'next-intl'

export default function ErrorPage({ reset }: { reset: () => void }) {
  const t = useTranslations()
  return (
    <>
      <h1>{t('load.failed')}</h1>
      <button type="button" className="btn-primary mt-4" onClick={reset}>{t('common.tryAgain')}</button>
    </>
  )
}
