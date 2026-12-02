# Release v0.6.0 — the chain keeps no settlement record

`VERSION` is bumped to `v0.6.0` by the integrator; this note records what
changed and what an operator must do.

## What changed

- **The chain commits outcomes and signs them; it holds no settlement
  end-state.** When a block makes an outcome due, the elected coordinator (the
  smallest roster pubkey) runs a FROST round over the bid's committed
  outcome-template digest and publishes the committee signature (kind **1451**).
  That is unchanged. What is gone is the chain's record of the money having
  moved.
- **The settle transaction is removed.** `settleTx` / `parseSettle` /
  `makeSettle` / `settleCheck` / `verifySettle` / `applySettle` (`chain/settle.go`)
  and the committed `Bid` fields `Settled`, `Out`, `SettledHeight`, `SettledAt`
  (`chain/app.go`) are deleted.
- **The chain no longer ingests the settlement carrier (kind 1452).**
  `KindSettlementCarrier` is out of `RelayKinds` (`chain/relayobserve.go`), and
  there is no carrier branch in `submitTx` / `EventTransaction`. 1452 stays a
  valid **relay-only** observation anyone may publish, but it is not a chain
  fact and the chain ignores it.
- **The chain publishes no refund/settle receipts.** `publishReceipts` and the
  `receipted` map are gone, with `ReceiptContent`, the receipt builders/parsers
  and the schemas (`chain/verdictpublish.go`, `chain/verdict.go`). Kinds **1443**,
  **1444** and **1452** are retired and the numbers are not reused
  (`chain/nostr.go`).
- **The escrow and the signing policy are untouched.** The 2-of-2
  `[bidder, committee]` `SIG_ALL` lock, the bidder's pre-signed settle/refund
  templates, the single strict template parser, the pinned-keyset denomination
  check, the 915 s lock floor (no re-lock) and both auction modes all stand.
  `UsedY` stays as the **escrow** double-spend guard at bid admission; only the
  entries the deleted settlement path wrote go with it.
- **Completion tracking moved to the executor.** With `bid.Settled` gone the
  coordinator must not re-sign forever: the in-memory `signed` set plus the 7-day
  `settleWindowSec` bound stop it. A restart may re-sign a still-due move for up
  to that window; the repeat is harmless because the signature is idempotent and
  readers dedupe by digest. The authoritative completion record is the executor's
  own crash journal ("swap performed"), **not** a chain fact.
- **Chain format is `"7"`** (`chain/node.go`). Removing committed `Bid` fields
  changes the committed state shape, so this release is a **wipe**, not an
  upgrade (ADR [0012](adr/0012-remove-settlement-record.md);
  `docs/PROTOCOL.md` §12). There is no migration.

### What the chain cannot do — stated plainly

The chain has **no mint client and no `SPENT?` check**. It cannot distinguish
"the swap happened" from "the swap never happened".

- A malicious executor **cannot forge outputs**: the committee signs only the
  bidder's committed template, whose outputs are re-derived from committed state.
- An executor **can withhold**. A withheld swap leaves no on-chain trace. Any
  documentation claiming the chain "verifies settlement" is wrong.

The pre-signed outcome templates are public, which is what makes a diversion
provable at all.

## Operator action

1. **Create a fresh chain root**: run `arena init` on a **new** root directory.
   **Never migrate state in place** — there is no migration and no format
   promotion; an old root is simply not read.
2. **Never run `arena init` against a root that holds escrows.** Init
   regenerates the FROST group key, which orphans every proof locked under the
   old group key. Init is for a fresh root only.
3. **Relay-only clients have no receipt to claim from.** The app's claim order
   falls through from `receipt` to `restore` (the public kind-1441 and
   `restoreBlindSignatures`) and to the last-resort locktime refund. Nothing on
   the chain side needs to change.
4. **Executors are separate, and the chain does not choose between them.** The
   facilitator service, the recipient's own wallet, or any other executor can
   carry a 1451 to the mint; two racing the same escrow both hit the mint and the
   second is refused as already spent.
