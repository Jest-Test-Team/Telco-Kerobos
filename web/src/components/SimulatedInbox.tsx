'use client'

import { useTranslations } from 'next-intl'
import { useCallback, useEffect, useState } from 'react'
import { api } from '@/lib/api'
import { useFormats } from '@/lib/time'
import type { InboxMessage } from '@/shared/types'
import { ErrorText, Live } from './ui'

/** What a phone would have shown. It never fills in the code. `sent` changes when a new code goes out. */
export function SimulatedInbox({ sent }: { sent: string }) {
  const t = useTranslations('inbox')
  const { clock } = useFormats()
  const [messages, setMessages] = useState<InboxMessage[] | null>(null)
  const [failed, setFailed] = useState(false)

  const load = useCallback(async () => {
    const reply = await api('GET', '/inbox')
    setFailed(reply.state !== 'messages')
    if (reply.state === 'messages') setMessages(reply.messages)
  }, [])
  useEffect(() => { void load() }, [load, sent])

  return (
    <section aria-labelledby="inbox-title" className="space-y-2 rounded-md border-2 border-dashed border-slate-500 bg-white p-3">
      <h2 id="inbox-title" className="font-semibold">{t('title')}</h2>
      <Live>
        {failed && <ErrorText>{t('failed')}</ErrorText>}
        {!failed && messages?.length === 0 && <p>{t('empty')}</p>}
      </Live>
      {!failed && messages && messages.length > 0 && (
        <ul className="divide-y divide-slate-300">
          {messages.map((message) => (
            <li key={`${message.sent_at}-${message.code}`} className="flex flex-wrap gap-x-3 py-1">
              <span>{t(message.channel)}</span>
              <span>{clock(Date.parse(message.sent_at))}</span>
              <span className="font-mono font-semibold">{t('code', { code: message.code })}</span>
              {message.superseded && <span><span aria-hidden="true">↻ </span>{t('replaced')}</span>}
            </li>
          ))}
        </ul>
      )}
      <button type="button" className="btn-secondary" onClick={() => void load()}>{t('refresh')}</button>
    </section>
  )
}
