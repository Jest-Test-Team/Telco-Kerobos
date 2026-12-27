# TelcoGuard

TelcoGuard is a verification service for proving possession of a phone number: network verification or a one-time
code by SMS or voice, a SIM swap check, policy, operator review and signed, transaction-bound evidence.

It is a demonstration. **All providers are simulated:** no real message is sent and nothing is paid for.

The core service is built and is in `services/`; `services/README.md` says how to run and test it. The design is
in `docs/`: start with `docs/architecture.md`. The API contract is `docs/api/openapi.yaml`, and the other
documents cover the evidence token, the database, open questions and what a real release would need.

## Layout

| Folder | Contents |
|---|---|
| `docs/` | Design documents, API contract and evidence examples |
| `services/` | One Go module: the core and the adapters |
| `demo-relying/` | The demo relying service, its own Go module (not yet created) |
| `web/` | The Next.js app, owned by the ui and frontend bot |
| `tests/` | Contract, end-to-end and security tests, owned by the qaqc bot |
