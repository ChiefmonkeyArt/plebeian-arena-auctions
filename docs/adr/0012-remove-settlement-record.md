# ADR 0012: The chain emits the signature and holds no settlement record

Status: accepted (owner decision 2026-12-01; chain format **7**, a wipe)

> **Supersedes ADR 0009's settlement-record half.** The two auction modes, the 2-of-2
> `[bidder, committee]` `SIG_ALL` escrow and push settlement stand. What no longer stands is
> ADR 0009's "settlements are recorded on chain": the settle transaction, the `settled`/`out`
> fields, the kind-1452 carrier and the kind-1443/1444 receipts are removed.

## Context

The chain's product is the committee signature (**kind 1451**). A block commits the outcome
(refund, or settle to the seller), the elected coordinator re-derives the bidder's pre-signed
outcome template from committed state, runs a FROST round over its digest, and publishes the
aggregate. An executor — the facilitator, or the recipient's own wallet — performs the mint
swap.

Recording the *final state of the system* adds nothing to that. Somebody still has to carry
the signed transaction to the mint; there may be several executors; and the chain must not
choose between them. The chain has **no mint client at all** (by design), so it cannot verify
that a swap happened even if it wanted to.

## Decision

The chain commits outcomes and signs them. It holds **no settlement end-state**.

- Removed from `Bid` (`chain/app.go`): `Settled`, `Out`, `SettledHeight`, `SettledAt`.
- Removed from the transaction path (`chain/settle.go`, `chain/app.go`): `settlePrefix`,
  `settleTx`, `parseSettle`, `makeSettle`, `settleCheck`, `verifySettle`, `applySettle`, and
  the `bid.Settled` liveness guards in `outcomeDue`/`dueMoves`.
- Removed the **kind-1452 ingest**: `KindSettlementCarrier` is not in `RelayKinds`
  (`chain/relayobserve.go`), and there is no carrier branch in `submitTx`/`EventTransaction`
  (`chain/main.go`, `chain/relaysubmit.go`).
- Removed the **kind-1443/1444 receipt publisher** (`publishReceipts` and its `receipted`
  map in `chain/verdictpublish.go`; `ReceiptContent`, the builders/parsers and the schemas in
  `chain/verdict.go`). Kind constants 1443/1444/1452 are retired and not reused
  (`chain/nostr.go`).
- **Kept**: kind 1451 and the whole signing path (`settlementElected`,
  `runSettlementSigner`, `settlementTick`, `releaseCoordinator`, FROST), the signing policy
  (`outcomeDue`, `settlementDestinations`, `settlementOutputs`, `splitAmount`), `dueMoves` as
  the signing worklist, and `UsedY` as the **escrow** double-spend guard at bid admission
  (`chain/app.go`).

### What the chain cannot do — state it plainly

There is no mint call and no `SPENT?` check. Therefore:

- A malicious executor **cannot forge outputs** — the committee signs only the bidder's
  committed template, and the outputs are re-derived from committed state.
- An executor **can withhold**. The chain cannot distinguish "the swap happened" from "the
  swap never happened". Any documentation claiming the chain "verifies settlement" is wrong.

### Completion tracking moves to the executor

With `bid.Settled` gone, the coordinator must not re-sign forever. The chain relies on its
existing **in-memory `signed` set** plus the 7-day `settleWindowSec` bound. A restart may
re-sign a still-due move for up to that window; the repeat is harmless because the signature
is idempotent and readers dedupe by digest. The authoritative completion record is the
executor's crash journal (`swap performed`), not a chain fact. **Do not add a chain field for
completion.**

### Chain format

Removing committed `Bid` fields is a state-shape change. Under the standing rule
(`docs/PROTOCOL.md` §12) this bumps the chain format from **6 to 7** (`chain/node.go`) and is
a **wipe**: `arena init -if-needed` archives the old ledgers and re-initialises. There is no
migration.

## Consequences

- Executors are not chosen by the chain, and their identity is not a chain fact. Two
  executors racing the same escrow both hit the mint; the second is refused as already spent.
- Relay-only clients no longer get a receipt to claim from; the app's claim order falls
  through from `receipt` to `restore` (the public kind-1441 and `restoreBlindSignatures`) and
  to the last-resort locktime refund. No chain consult is needed on any path.
- The chain publishes no settlement artefact, so a withheld swap leaves no on-chain trace.
  The pre-signed templates are public, which is what makes a diversion provable at all.
- The settlement-record tests are deleted, not skipped; the tests for the signing path,
  escrow admission (`UsedY`) and V4V signing outputs survive.