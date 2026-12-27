'use client'

import { useTranslations } from 'next-intl'
import { useEffect, useState } from 'react'
import { Heading, Live } from './ui'

export function Checking({ offline, onDifferentNumber }: { offline: boolean; onDifferentNumber: () => void }) {
  const t = useTranslations()
  const [slow, setSlow] = useState(false)
  useEffect(() => {
    const timer = setTimeout(() => setSlow(true), 4000)
    return () => clearTimeout(timer)
  }, [])

  return (
    <div className="space-y-4">
      <Heading>{t('checking.title')}</Heading>
      <Live>
        {offline ? (
          <p className="notice"><span aria-hidden="true">⚠</span>{t('checking.offline')}</p>
        ) : (
          <>
            <p className="flex items-center gap-2">
              <span aria-hidden="true" className="size-4 rounded-full border-2 border-slate-400 border-t-blue-800 motion-safe:animate-spin" />
              {t('checking.asking')}
            </p>
            <p>{slow ? t('checking.slow') : t('checking.usual')}</p>
          </>
        )}
      </Live>
      <button type="button" className="btn-secondary" onClick={onDifferentNumber}>{t('common.differentNumber')}</button>
    </div>
  )
}
