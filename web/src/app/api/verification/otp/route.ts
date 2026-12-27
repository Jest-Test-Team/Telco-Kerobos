import type { NextRequest } from 'next/server'
import { handle, submitCode } from '@/server/bff'

export const POST = (request: NextRequest) => handle(request, submitCode)
