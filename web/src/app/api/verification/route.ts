import type { NextRequest } from 'next/server'
import { current, forget, handle, start } from '@/server/bff'

export const dynamic = 'force-dynamic'

export const GET = (request: NextRequest) => handle(request, current)
export const POST = (request: NextRequest) => handle(request, start)
export const DELETE = (request: NextRequest) => handle(request, forget)
