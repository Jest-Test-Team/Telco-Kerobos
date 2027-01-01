# TelcoGuard web

The screens a person uses to prove they control a phone number (UX draft 5, screens S1 to S5), in English
(`/en/verify`) and Traditional Chinese (`/zh-Hant-TW/verify`), and the operator dashboard (screens D0 to D2) at `/en/dashboard` and
`/zh-Hant-TW/dashboard`. **All providers are simulated.**

Node 24 and pnpm 11 (pinned in `package.json`). Next.js telemetry is off in every script.

```sh
nvm use                 # Node 24.12.0, from .nvmrc
pnpm install
TELCOGUARD_BACKEND=standin pnpm dev     # http://127.0.0.1:3000
```

## Configuration (server side only)

| Variable | Meaning |
|---|---|
| `TELCOGUARD_BACKEND` | `api` or `standin`. Required: with neither, every request shows an error. |
| `TELCOGUARD_API_URL` | The verification API. Default `http://127.0.0.1:8080`. |
| `TELCOGUARD_API_KEY` | A tenant key with `verifications:write`, `verifications:read` and `demo:inbox`. In the demo, the key `web` of tenant `demo-a` in `services/.local/demo-keys.json`. |
| `TELCOGUARD_AUDIENCE` | Default `routekit`. |
| `TELCOGUARD_CLIENT_IP_HEADER` | Set **only** behind a reverse proxy that writes this header; its last entry is used as the person's address. Unset, everyone is `127.0.0.1` and shares the API's per-address limits (10 starts in 10 minutes). |
| `TELCOGUARD_SECURE_COOKIES` | `false` only to try the app over plain HTTP in a browser that refuses `Secure` cookies on loopback. |

| `TELCOGUARD_PUBLIC_ORIGIN` | The address operators reach the dashboard at, for the sign-in return. Default: the request's own host, which the sign-in service must have registered exactly. |

The operator routes use `TELCOGUARD_API_URL` with the operator's own session and never the API key. The phase 3
service answers them; from a service that does not (`501`), the dashboard says so.

`standin` refuses to run when `TELCOGUARD_API_URL` or `TELCOGUARD_API_KEY` is set, and a configured service
that fails is never replaced by the stand-in.

**If `TELCOGUARD_CLIENT_IP_HEADER` names a header while no reverse proxy stands in front**, the browser writes
that header, so anyone can choose the address recorded as theirs: a new one for every request gets round the API's
limits per address, another person's uses up that person's, and what is recorded is false. When the variable is
not set, all users share one address (`127.0.0.1`) for the limits per address.

### The browser's address on operator routes

`pnpm dev` and `pnpm start` load `preload/peer.cjs` (`node --require`), which notes the address of each
connection. Every operator request to the service then carries that one address in `X-Forwarded-For`, for the
service to count by if it lists this server in `trusted_proxies`. Nothing the browser sends is passed on, and
behind a reverse proxy the address is the proxy's. Tenant requests carry no such header. Started any other way,
such as `next start` alone, the server sends no address and says so once in its log.

## How it fits together

The browser calls only `/api/verification*`. Those routes hold the API key, keep the browser session in an
HTTP-only cookie whose hash is the `session_binding`, and rebuild every answer field by field
(`src/server/sanitise.ts`). The screens follow `status` and `next_actions`.

A start that has not been answered is remembered in the server process for up to 15 minutes, number included
until the answer arrives, so that a reload repeats it with the same idempotency key. So run one copy.

## Dashboard demo

With `TELCOGUARD_BACKEND=standin`, open `/en/dashboard`. Sign-in goes to a plainly fake page at
`/api/standin/idp` with two reviewers, a view-only operator, an account without access and two faults. That
page is `404` unless the stand-in is configured. The stand-in starts with a few made-up cases; waiting ones close
after at most 20 minutes, so make new ones on `/en/verify` with the scenario "Needs a person to review", or
restart the server.

The browser calls only `/api/operator/*`. The session token is an HTTP-only `__Host-` cookie; page script holds
the CSRF token in memory and sends it with each change. Answers are rebuilt field by field
(`src/server/operator/sanitise.ts`), and typed text that could hold a number is withheld.

## Tests

```sh
pnpm typecheck
pnpm test:unit          # stand-in and server rules against docs/api/openapi.yaml
pnpm build && pnpm test:e2e     # every state in both languages, with axe
```

The browser tests run the verification screens in one worker and the dashboard in the others, each dashboard
worker with its own servers. Ports start at 3610; set `TG_TEST_PORTS` if they are taken, and `TG_WORKERS`
(default 3) to use fewer on a busy computer.

Against a running service (build first). The tests use the key `web` of tenant `demo-a`, and the key
`relying` where a relying service would read a result. They are written for the phase 3 service: one of them runs
the scenario `review_queue_full`, which a phase 2 service refuses, so that test fails there. Start from a fresh
database (a database made before phase 3 must be recreated anyway, for the new support references): a run uses up
about 90 of the 500 usable test numbers, and no number is used twice against one database. The count is kept by key
id in `.telcoguard-test-numbers/` beside the key file. Running `demo-seed` again on a used database restarts the
count, so that too needs a fresh database.

```sh
TG_REAL_URL=http://127.0.0.1:8080 TG_REAL_KEYS=/path/to/demo-keys.json pnpm test:real
```

`pnpm exec playwright install chromium` once, before the first browser run.
