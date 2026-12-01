# ADR 0012: Validators carry out settlement again (instant outbid refunds)

Status: proposed (2026-12-01, @ChiefmonkeyArt; review @maxime-tt)
Restores: ADR 0009 "Validators push every settlement" (accepted 2026-11-12)
Companion: Reckless ADR-0070 "Validators refund every outbid bid at once"

## Context

ADR 0009 had the validators move every escrow the moment a block made the move
due, so an outbid bidder got their sats back at once and could bid again.
Commit `97433ad` (2026-11-24, "autonomous settlement coordinator, kinds
1451/1452") removed `chain/settler.go`. Validators kept signing (kind 1451), but
executing moved to a separate facilitator. That facilitator was not running, and
the bidders' own apps became the executor. On the live relay, 500 of 500 refunds
landed only after the lot ended (median 18 s after close, while the 1451 was
signed a median 5 s after the outbid). In a bidding war, every rebid then locks
the full amount again, and nobody locks 5x to 10x the price of a lot.

`outcomeDue` never changed: an outbid leg has always been refundable at once.

## Decision

Every validator runs the settlement pass (`runSettlementSigner`) with an executor
(`settlement_execute.go`):

1. **Rank and failover.** Validators are ranked by pubkey (`settlementRank`).
   Rank 0 signs and executes a due move at once; rank k takes over once the move
   has waited k x `settlementFailoverSec` (5 s). The 1451 is still published, so
   any other executor can help.
2. **Execute.** The validator swaps the escrow at the mint with the committed
   template's outputs and the witness `[bidder pre-signature, committee
   signature]` (the unchanged 2-of-2 SIG_ALL spend). It unblinds the answer,
   checks every DLEQ proof and submits the settle tx to its own RPC.
3. **Someone else got there first.** If the mint refuses because the proofs are
   spent, the validator restores the committed outputs (NUT-09) and submits the
   same settle tx. "Already settled" counts as success.
4. **A failed relay publish does not block the money.** A refused swap backs off
   for `settlementRecheckSec` (15 s).

The validator stays an executor only. It builds no outputs and picks no
destination, and `verifySettle` on every validator checks the recorded proofs
against the committed template. The facilitator stays optional.

## Consequences

- An outbid bid is back in the bidder's wallet within seconds, during anti-snipe
  extensions too, with no browser open and no click.
- No consensus, state-format or event-kind change, so no chain wipe is needed.
- Tests: `chain/settlement_execute_test.go`.
