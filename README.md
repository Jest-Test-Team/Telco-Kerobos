# TelcoGuard

TelcoGuard is a verification service for proving possession of a phone number: network verification or a one-time
code by SMS or voice, a SIM swap check, policy, operator review and signed, transaction-bound evidence.

It is a demonstration. **All providers are simulated:** no real message is sent and nothing is paid for.

Phase 1 is built: the core service in `services/` and the screens a person uses in `web/`. The design is in
`docs/`: start with `docs/architecture.md`. The API contract is `docs/api/openapi.yaml`, and the other
documents cover the evidence token, the database, open questions and what a real release would need.

## Run the service and the screens

1. Start the service from `services/`, as `services/README.md` says. `demo-seed` writes the demo keys to
   `services/.local/demo-keys.json`.
2. Start the screens from `web/`, as `web/README.md` says, with `TELCOGUARD_BACKEND=api` and `TELCOGUARD_API_KEY`
   set to the key `web` of tenant `demo-a` from that file (the demo relying service takes the key `relying`). Keep the key in the server's environment only. Set
   `TELCOGUARD_API_URL` if the service does not listen on `http://127.0.0.1:8080`.

The screens are then at `http://127.0.0.1:3000/en/verify` and `http://127.0.0.1:3000/zh-Hant-TW/verify`.

## Layout

| Folder | Contents |
|---|---|
| `docs/` | Design documents, API contract and evidence examples |
| `services/` | One Go module: the core and the adapters |
| `demo-relying/` | The demo relying service, its own Go module (not yet created) |
| `web/` | The Next.js app with the verification screens, owned by the ui and frontend bot |
| `tests/` | Contract, end-to-end and security tests, owned by the qaqc bot |
