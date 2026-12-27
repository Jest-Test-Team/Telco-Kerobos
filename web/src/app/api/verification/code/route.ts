import type { NextRequest } from 'next/server'
import { handle, sendCode } from '@/server/bff'

export const POST = (request: NextRequest) => handle(request, sendCode)
