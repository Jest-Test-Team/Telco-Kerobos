# Two code sends: screens report

Branch `killinger-dev/telcoguard-phase2-web`, from `f1fcd27`. Only `web/` changed. Not pushed.

## Commits

| Commit | What |
|---|---|
| `e1af3c6` | The stand-in allows two code sends per verification |
| `9b5ea4c` | The code screen says when no more codes can be sent, and never asks for one then |
| `31ff8d0` | The test ports can be moved (`TG_PORT_OFFSET`, since replaced by `TG_TEST_PORTS`) |
| `8635c3e` | No send is offered after the second, and a late one is shown |
| `163f809` | Real-service tests: the third-send test replaced by two for the new limit |
| `ba01ddf`, `3f41715`, `912a0ec` | Phase 1 test fixes, cherry-picked from `063b8ed`, `9943f80`, `91067d6` |
| `a37dc46` | The waiting screen checks once more when closing time passed during another check |
| `8ddfe2e`, `c5388ce` | Test numbers counted per database, cherry-picked from the phase 1 branch |

## Test result

`TG_PORT_OFFSET=200 pnpm test` on Node 24.12.0 at `c5388ce`: typecheck clean, unit 70 passed,
Playwright 187 passed, 0 failed. `TG_PORT_OFFSET` existed only on that branch; after the merge with the
phase 2 service branch, set `TG_TEST_PORTS` instead (for example `TG_TEST_PORTS=4200 pnpm test`).

An earlier run at `163f809` had 181 passed and 2 failed, on Node 26 by mistake and at a load of about 80.
Both failures were races in the tests and are fixed: the inbox was read before the second code arrived,
and the closing-time race fixed by `912a0ec`.

## Wording changes

| Key | English | 繁體中文 |
|---|---|---|
| `code.resent` (changed) | New code sent. The earlier code no longer works | unchanged |
| `code.unknownDeliveryNoMore` (new) | We may not have reached your phone. If the code arrives, you can still enter it | 可能未能送達您的手機。若您收到驗證碼，仍可在此輸入 |
| `code.outcomeUnknownNoMore` (new) | We couldn't tell if that code was accepted. Try it again | 無法確定該驗證碼是否已通過，請再試一次 |

The existing `code.noMore` notice now also shows whenever no send action is offered.

## To know

- The IPv4 and IPv6 /64 address limits need no screen change.
- After two sends, starting again with the same number in the same browser session is refused by the
  hourly limit (429). Another number, or waiting, works.

## Not run

The real-service tests (`pnpm test:real`) have not been run on this branch: the service has not built
these limits yet. The two new real-service tests have therefore never run.
