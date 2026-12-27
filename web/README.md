# TelcoGuard web

The screens a person uses to prove they control a phone number (UX draft 5, screens S1 to S5), in English
(`/en/verify`) and Traditional Chinese (`/zh-Hant-TW/verify`). **All providers are simulated.**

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
| `TELCOGUARD_API_KEY` | A tenant key with `verifications:write`, `verifications:read` and `demo:inbox`. In the demo, the key `full` of tenant `demo-a` in `services/.local/demo-keys.json`. |
| `TELCOGUARD_AUDIENCE` | Default `routekit`. |
| `TELCOGUARD_CLIENT_IP_HEADER` | Set **only** behind a reverse proxy that writes this header; its last entry is used as the person's address. Unset, everyone is `127.0.0.1` and shares the API's per-address limits (10 starts in 10 minutes). |
| `TELCOGUARD_SECURE_COOKIES` | `false` only to try the app over plain HTTP in a browser that refuses `Secure` cookies on loopback. |

`standin` refuses to run when `TELCOGUARD_API_URL` or `TELCOGUARD_API_KEY` is set, and a configured service
that fails is never replaced by the stand-in.

## How it fits together

The browser calls only `/api/verification*`. Those routes hold the API key, keep the browser session in an
HTTP-only cookie whose hash is the `session_binding`, and rebuild every answer field by field
(`src/server/sanitise.ts`). The screens follow `status` and `next_actions`.

A start that has not been answered is remembered in the server process for up to 15 minutes, number included
until the answer arrives, so that a reload repeats it with the same idempotency key. So run one copy.

## Tests

```sh
pnpm typecheck
pnpm test:unit          # stand-in and server rules against docs/api/openapi.yaml
pnpm build && pnpm test:e2e     # every state in both languages, with axe
```

Against a running phase 1 service (build first). Start it from a fresh database: a run uses up about 90 of the
500 usable test numbers, and no number is used twice against one database. The count is kept by key id in
`.telcoguard-test-numbers/` beside the key file. Running `demo-seed` again on a used database restarts the
count, so that too needs a fresh database.

```sh
TG_REAL_URL=http://127.0.0.1:8080 TG_REAL_KEYS=/path/to/demo-keys.json pnpm test:real
```

`pnpm exec playwright install chromium` once, before the first browser run. If the test ports are taken, set
`TG_PORT_OFFSET` (for example `100`).
