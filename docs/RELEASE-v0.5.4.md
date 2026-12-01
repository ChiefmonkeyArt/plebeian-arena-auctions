# Release v0.5.4: validators refund outbid bids at once

- **Validators carry out settlement again** ([ADR 0012](adr/0012-validators-execute-settlement-again.md), restoring ADR 0009). An outbid bid is back in the bidder's wallet within seconds, during anti-snipe extensions too, with no browser open. Rank failover: 5 s per rank.
- **The facilitator is optional.** It may still run as an extra executor; a second swap is refused by the mint and the chain records each move once.
- **No chain wipe.** No consensus, state-format or event-kind change. Deploy: rebuild the gateway binary and restart the four validators one at a time (3 of 4 keep the chain running).
- Tests: `chain/settlement_execute_test.go`; `go test ./...` passes.
