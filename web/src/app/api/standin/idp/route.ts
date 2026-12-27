/** The simulated sign-in service. Not found unless the server is configured to use the stand-in. */
import { NextResponse, type NextRequest } from 'next/server'
import { loadConfig } from '@/server/config'
import { idpPage } from '@/server/standin/idp-page'

function simulated() {
  try {
    return loadConfig().standIn
  } catch {
    return undefined
  }
}

const notFound = () => new NextResponse(null, { status: 404 })

function serve(params: URLSearchParams): NextResponse {
  const standIn = simulated()
  if (!standIn) return notFound()
  const result = idpPage(standIn, params)
  if ('redirect' in result) return new NextResponse(null, { status: 303, headers: { Location: result.redirect } })
  return new NextResponse(result.html, { status: result.status, headers: { 'Content-Type': 'text/html; charset=utf-8' } })
}

export const GET = (request: NextRequest) => serve(request.nextUrl.searchParams)

// No origin check: under our `Referrer-Policy: no-referrer` a form post says `Origin: null`, and the unguessable
// `state` it carries is what ties it to a sign-in the dashboard started.
export async function POST(request: NextRequest) {
  // Whether it exists at all is settled before anything in the request is read.
  if (!simulated()) return notFound()
  const form = await request.formData().catch(() => new FormData())
  return serve(new URLSearchParams([...form].map(([k, v]) => [k, String(v)])))
}
