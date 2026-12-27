import type { NextRequest } from 'next/server'
import { blockEvidence } from '@/server/operator/bff'

export const POST = async (request: NextRequest, { params }: { params: Promise<{ id: string }> }) =>
  blockEvidence(request, (await params).id)
