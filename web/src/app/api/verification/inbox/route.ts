import type { NextRequest } from 'next/server'
import { handle, inbox } from '@/server/bff'

export const dynamic = 'force-dynamic'

export const GET = (request: NextRequest) => handle(request, inbox)
