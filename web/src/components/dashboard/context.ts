'use client'

import { createContext, useContext } from 'react'
import type { OperatorReply, SessionView } from '@/shared/operator'

export interface DashboardContext {
  session: SessionView
  /** The service's time now, from the last answer and this device's clock. */
  serverNow: number
  call: <T>(
    method: 'GET' | 'POST',
    path: string,
    options?: { body?: unknown; write?: boolean; background?: boolean; deciding?: boolean },
  ) => Promise<OperatorReply<T>>
  /** Leaves for the sign-in service and comes back to this page. */
  signInAgain: () => void
  refreshSession: () => void
  navigate: (to: string) => void
  /** `/en/dashboard` */
  base: string
  setWaiting: (count: number) => void
}

export const Dash = createContext<DashboardContext | null>(null)
export const useDash = () => useContext(Dash)!
