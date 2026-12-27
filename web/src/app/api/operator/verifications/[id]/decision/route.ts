import type { NextRequest } from 'next/server'
import { decide } from '@/server/operator/bff'

export const POST = async (request: NextRequest, { params }: { params: Promise<{ id: string }> }) =>
  decide(request, (await params).id)
