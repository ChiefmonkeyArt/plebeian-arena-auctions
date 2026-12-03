# Release v0.6.1: validators carry out settlement, record-free

See [ADR 0013](adr/0013-validators-execute-record-free.md).

## What changed

- **Every validator runs the settlement pass.** By rank (sorted roster pubkeys), a
  validator signs a due outcome, publishes kind 1451 and swaps the escrow at the mint
  itself. Rank *k* waits *k* × 5 s and first checks the mint. A spent escrow counts as done
  only if the committed outputs restore with a valid DLEQ; otherwise it is reported
  as unresolved.
- **Signing no longer depends on one validator.** Previously only the smallest-pubkey
  validator ever signed.
- **Nothing is written to the chain.** Completion goes to
  `<home>/data/settlement-journal.jsonl`.
- **`/status` shows settlement counters:** signed, executed, completed elsewhere,
  failed, unresolved (with the latest moves), past locktime and expired. A move that
  leaves the 7-day window unfinished is counted and logged, no longer dropped silently.
- **Safety rails:** panic recovery, a locktime guard, no HTTP redirects to the mint,
  and per-move deadlines on a bounded worker pool.

## What an operator must do

- Rebuild from this `main` and restart the node unit. **No wipe**: chain format stays
  `7`, and no kinds or wire formats change.
- Each validator needs outbound HTTPS to the committed mint.
- The facilitator may keep running; it is now optional.
- Watch `settlement.unresolved` and `settlement.expired` on `/status`; both should
  stay at 0.

## Still to test live

- Two validators: stop rank 0 mid-round and confirm rank 1 signs and carries out the
  move.
