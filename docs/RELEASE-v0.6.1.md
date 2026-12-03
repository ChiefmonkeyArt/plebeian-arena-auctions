# Release v0.6.1: validators carry out settlement, record-free

See [ADR 0013](adr/0013-validators-execute-record-free.md).

## What changed

- **Every validator runs the settlement pass.** By rank (sorted roster pubkeys), a
  validator signs a due outcome, publishes kind 1451 and swaps the escrow at the mint
  itself. Rank *k* waits *k* × 5 s and first checks the escrow is still unspent.
- **Signing no longer depends on one validator.** Previously only the smallest-pubkey
  validator ever signed.
- **Nothing is written to the chain.** Completion goes to
  `<home>/data/settlement-journal.jsonl`.
- **Safety rails:** panic recovery, a locktime guard, no HTTP redirects to the mint,
  and per-move deadlines on a bounded worker pool.

## What an operator must do

- Rebuild from this `main` and restart the node unit. **No wipe**: chain format stays
  `7`, and no kinds or wire formats change.
- Each validator needs outbound HTTPS to the committed mint.
- The facilitator may keep running; it is now optional.
