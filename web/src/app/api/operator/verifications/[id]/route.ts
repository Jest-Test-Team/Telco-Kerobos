import type { NextRequest } from 'next/server'
import { readCase } from '@/server/operator/bff'

export const GET = async (request: NextRequest, { params }: { params: Promise<{ id: string }> }) =>
  readCase(request, (await params).id)
