# HANDOVER — validator-side workstreams (arena chain, `plebeian-arena-auctions`)

**For:** the session implementing chain-side changes in `plebeian-arena-auctions`.
**From:** the market-side session (auctions UI + escrow plan). **Written** 2026-11-17.
**Status:** A is owner-ruled and ready; B and C are defects measured on this host; D is the chain half of the
market plan's increment 9; E is the suite currency. This document **supersedes and absorbs**
`HANDOVER-2026-11-17-state-commit-heartbeat.md`.

---

## 0. Read this first — the single most important question

**Confirm your base:** `~/work/arena-merged-ref`, branch `feat/auctions-merged-protocol` @ **`3379305`**
("per-validator verdicts and state commitments on the relay", 2026-11-13, origin
`https://github.com/maxime-tt/plebeian-arena-auctions.git` — our fork of ChiefmonkeyArt's upstream), or a
descendant. `chain/verdictpublish.go` must contain
`needCommit := height%p.every == 0 || publishedVerdict || p.lastCommit == 0` — **line 173** there.

If either is untrue, **stop and report**: this protocol exists on this host in three divergent copies and only
one of them is the one to change (§7.3).

**Then make your own worktree** (one writer per tree):
`git -C ~/work/arena-merged-ref worktree add ~/work/wt-validator -b feat/validator-workstreams`

---

## 1. Workstream A — the kind-1447 state-commitment heartbeat *(owner-ruled, implement)*

**Owner's ruling:** *"a 10s max publish window interval sounds like a good middle ground, and especially a more
frequent publish if the block height moves."*

**Why it matters.** The market app renders auction surfaces from the relay only (no validator in the read path)
and must judge its **rules** — is the anti-snipe window open, has the end passed, is a lock settleable — against
**committed chain time**, not the browser clock. Its anchor is the 1447 commitment, which carries a signed
`time` and the height it belongs to. The escrow's terms are expected to ride this event too (§4).

**What exists (measured on the base):** `chain/verdict.go`: `KindStateCommit = 1447`, schema
`arena.statecommit.v1`, `StateCommitmentContent{Schema, Height, AppHash, Time}`, `StateCommitEvery = 100`
blocks, `BuildStateCommitmentEvent(sk, height, appHashHex, at)` always writes `Time`. `chain/verdictpublish.go`:
`Run(ctx, interval)` (:138) ticks `Step(ctx)` (:155) — the node passes `time.Second` (`node.go:643`) — and `Step`
publishes when `height%p.every == 0 || publishedVerdict || p.lastCommit == 0`, then sets `p.lastCommit = height`.
`p.now()` is injectable: *"Step is also exported so a caller can drive it explicitly (and a test can hold the
clock)."*

**The defect is the gate, not the cadence.** Blocks are produced **on demand**, not on a timer — `node.go`'s
`runCloser` says so: *"With blocks on demand nothing else would make the block that closes an idle lot."* So
`height % 100 == 0` has **no wall-time bound**: an idle auction can leave the chain time stale indefinitely.

**The change.**
1. `PublisherConfig`: add `MaxInterval time.Duration`, defaulting to a new
   `StateCommitMaxInterval = 10 * time.Second`.
2. In `Step`, publish if **any** holds: `publishedVerdict` (unchanged); the first-ever publish
   (`p.lastCommitTime == 0`); **the height moved** (`height != p.lastCommitHeight`); **the heartbeat**
   (`p.now()-p.lastCommitTime >= maxIntervalSeconds` — this is the point of the change).
3. On success record **both** `lastCommitHeight` and `lastCommitTime`.
4. **Retire `StateCommitEvery` as the gate** (grep for other readers first; delete it and `p.every` if only the
   default reads it, else keep it with a comment saying it is no longer the gate).
5. Wire `MaxInterval` through `node.go`'s `PublisherConfig{...}` (:627-628) and a flag in the house style
   (`fs.String("root", …)`, `fs.Var(&relays, "relay", …)`), e.g.
   `fs.Duration("commit-max-interval", 10*time.Second, "maximum wall-clock gap between state commitments")`.
6. **No minimum gap — withdrawn (§8.1, owner-ruled).** The heartbeat is an **ephemeral** kind, so there is no
   storage cost to bound: publish as often as the ticker allows and let the height-moved condition fire on every
   tick. Do not retry or alarm on a pulse the relay dropped for having no listeners.

**Tests to add** (the publisher's own files, `chain/verdictpublish_relay_test.go` / `verdict_test.go`):
1. **Idle-chain heartbeat** — hold the clock, keep the height fixed, advance past the interval → a commitment is
   published. *On the base commit this must fail.*
2. **Height move** — the interval has not elapsed and the height changes → a commitment is published.
3. **No spam** — same height and inside the interval → nothing published.
4. **First pass still publishes** (the write-path proof survives).
5. **`Time` advances** between two heartbeats at **one height**, and the anchor is still `(height, app_hash)`.
6. Every existing publisher and relay test stays green.

**Must not happen:** no change to the **stored commitment's** kind, schema, mandatory `(height, app_hash)` anchor
or the meaning of `Time`; no replaceable-kind work (owner-ruled the wrong shape — §8.1). **The heartbeat is a
separate, EPHEMERAL kind** and is the one deliberate exception to the series being regular: `chain/nostr.go`'s
rationale (*"an ephemeral kind would silently drop auction traffic"*) applies to **auction traffic**, not to a
pulse whose loss costs nothing — so amend `TestKindMapIsRegularRange` with an explicit, documented exception
rather than loosening it.

**Not yours, but you should know it exists:** the market read dedupes commitments by
`(validator, height, app_hash)` — **`time` is not in the key** — so heartbeats at one height would collapse and
the newest `time` would be lost. That fix is market-side.

---

## 2. Workstream B — restart-proof ingestion *(new; the owner asked for this explicitly)*

**The owner's requirement:** *"for a real production instance we will need to ensure the validators are capable
of picking back up after they left off, even with `-relay`."*

**Measured today (reproduced twice, including on the deployed unit at 13:44:55):** at every cold start the
events already waiting on the relay are **dropped**:

```
relay observer: submit failed for <event id>: broadcast rejected: endpoint is closed while node is catching up
```

and they are **never retried**. The observer also subscribes `since=beginning` on each start
(`relay observer: subscribing to wss://relay.playday.it since=beginning kinds=[1440 1441]`), which re-reads
everything ever and races the node's readiness.

**What to build:**
- **Retry with backoff** on a refused submit. `endpoint is closed while node is catching up` is a *transient*
  condition, not a terminal answer — today it is treated as one and the event is lost.
- A **durable cursor** (last processed event id / `created_at` per relay) so a restart re-ingests only what it
  missed, instead of the whole history.
- Reconnect-safe behaviour: a relay reconnect must not skip the gap it was disconnected for.
- **Idempotency** is already there (`TestRelayIngestDuplicatePublishCommitsOnce`); keep it.

**Acceptance (each with its evidence):**
1. Publish events to the relay **while the chain is down**; start it; **every** event is in committed state.
2. `systemctl --user restart arena-chain.service` **mid-auction** → the lot still closes on time and the payout
   is pushed (the auction is not lost by the restart).
3. A restart re-ingests only the missed window, and the log shows the cursor it resumed from.
4. `go test ./...` still 113/113 (or better) with `ARENA_TEST_MINT` and `NAK_BINARY` set (§7.1).

---

## 3. Workstream C — block-production latency and `/api/tx` semantics *(new; root-caused)*

**Symptom the owner asked about:** in some runs a **bid never commits** — the acceptance suite times out
waiting 15 s (`timeout waiting for bid commit`), which looked like an anti-snipe bug. It is not.

**Root cause, measured with a purpose-built probe** (three anti-snipe lots, two bids each, the tx polled by hash
at all four validators and the mempools sampled every second):

```
it1: bid2 submitted via=relay hash=undefined late=-
it1: mempools immediately after submit: 0/0/0/1
   +5s … +20s  inState=false  h=86  mem=0/0/0/0     ← height frozen for 20 s with work pending
it1: bid2 committed=false        (it2 and it3: committed within 1 s)
```

**Two distinct defects.**

1. **A tx in a validator's mempool did not produce a block for over 20 s.** "Blocks on demand" is *delayed* in
   practice; the repo's own README describes blocks as coming "only when there is something to commit, plus one a
   minute as a heartbeat", so the worst case is a ~60 s wait. The bid does land later — which is why the mempools
   looked empty when inspected afterwards. A client waiting 15 s (as the suite does) sees a timeout.
2. **With `-relay`, `/api/tx` is worse than it looks.** It publishes to the relay and returns
   `200 {"ok":true,"via":"relay"}` **without submitting to any validator** (`main.go`:
   `if publisher != nil { … writeJSON(200, …); return }`). The event's fate then rests entirely on the observer
   hop of §2 — which drops a refused submit and never retries — and `hash` is empty on that path, so a client
   cannot even poll the tx it was told was accepted.

**Fix directions** (the policy choice is §8.1):
- a pending tx should **trigger a block promptly**, or the design must state the heartbeat latency and every
  client must outwait it;
- **`/api/tx` must not report ok on a relay publish alone** — either submit directly as well, or wait for the
  commit it is claiming, and always return the tx hash so the caller can poll;
- the observer fixes in §2 remove the second defect's sharp edge.

**Acceptance:** with a tx in a mempool, a block commits within the stated bound (and the bound is documented);
`/api/tx`'s `ok` means *accepted and pollable*; and a bid placed on an anti-snipe lot in quick succession commits
without a client-side retry.

---

## 4. Workstream D — publish the escrow's terms to the relay *(chain half of the market plan's increment 9)*

**Why.** The escrow's key is the chain's own **FROST group key**, and the market app currently has no relay
source for it: the chain publishes only the commitment, whose content is `schema, height, app_hash, time` — a
hash, not the params. The app's own HTTP config read is being **deleted** (market side), so without this the
escrow would have no source for the key it must lock to. Concretely: `arena init` regenerates the group key on
**every** run (five different values observed today), so any hardcoded committee key locks escrows to a key this
deployment cannot sign for.

**What to publish, at minimum:** `GroupKey` (the FROST escrow key), `MintURL`, `KeysetID`, `Keys`,
`SettlementSafetySec`, `BidToConsensusLatencySec`, `MinWindowSec`, `MaxWindowSec`, `MinDurationSec`,
`MaxDurationSec`, `MaxProofs`, `Threshold`, and the validator roster.

**Rules to state, not to leave implicit:**
- **Consistency:** the params in the event must be the ones committed in the app hash it names, so a client that
  reads params + height can tell they belong together.
- **`params_version`:** carry one, so a client can check the params it trusts against the commitment it trusts.
- **Cadence:** publish **on change as well as on the cadence**. The commitment cadence is every 100 blocks, which
  is fine for a clock but far too slow for escrow terms — a roster, mint or window change would otherwise lag the
  app by up to 100 blocks, and a lock built on a stale key is the unspendable class.

**Form is the owner's call (§8.2).** Acceptance: a client can read every term from the relay alone, and a lock
assembled from them has `pubkeys` equal to the published `GroupKey`.

---

## 5. Workstream E — the acceptance suite (`tests/e2e.mjs`)

The suite **could not have gone green** on the base. Five fixes were made, each measured before being changed,
**none of them a chain defect** — take them as a branch (`d7s2/e2e-suite-currency`, commit `738413c`, local only
until the owner rules on §8.5) or re-apply them:

1-4. the auction **state key is the coordinate** `1440:<seller>:<d>`, not the Nostr event id — `auctions[cr.coord]`
     is FOUND, `[cr.id]`/`[cr.rootId]` undefined, every state key starts with `1440:`, and the shipped
     `web/src/main.js` reads by the same keys. Bids really are keyed by event id (`s.Bids[ev.ID]`).
5.  the anti-snipe **window minimum is 60 s** (`anti-snipe window must be 60-900 seconds`), not the 15 s the suite
    used; the fixture, the reset assertion, the close wait and the label moved to 60 s. The market app's own
    presets are 1/5/15 **minutes**, so it already agreed with the chain.
Plus two measurement fixes found by running it: refusing to settle an already-settled escrow can arrive from the
**mint** ("proofs already spent") as well as from the validators; and "idle chain makes no blocks" now waits for
real quiescence (3 s with no new block) before sampling.

**And one more, tied to §3 — owner-corrected:** the suite's 15 s bid-commit wait must **stay as it is**, and §3
must be fixed instead. The owner's ruling: *"Why are we waiting for a full heartbeat interval in order to have
confirmations? My expectation was that the heartbeat timing works when there are no bids as a background, but if
bids are coming in the confirmations are posted immediately after they are in the chain."* That is right — a bid
confirmation is the **block commit**, not the commitment cadence, and the commitment's job is only to keep the
clock fresh while nothing happens. A client that has to wait for a heartbeat to see its own bid is a design
error, not a test-tuning problem. Judge the suite against **`MERGED-PROTOCOL-SPEC.md`**, not the
README: the README still documents the `/api/release` pull path the spec retires (the code has already dropped
it — `api/release` appears nowhere in `chain/` or `web/`) and still advises `LOCK_MARGIN=30`, a flag that is
**retired** as a lock driver (spec §10).

---

## 6. Evidence, gates and definition of done

- **A plan, a design note or a summary is not the deliverable.** The deliverable is the working change.
- Per workstream: the change; `go test ./...` counts **before and after** on your own clean tree; `git rev-parse
  HEAD` **and the real push output**; and the file list of your commit.
- **Run the suite non-skipping:** `ARENA_TEST_MINT=http://127.0.0.1:3338 NAK_BINARY=~/.local/bin/nak go test
  -count=1 -v ./...` → **113 pass / 0 skip / 0 fail** is the baseline measured here (§7.1).
- **Never weaken an assertion to make a gate pass.** If a gate is red for an unrelated reason, record it as a
  finding.
- Workstream acceptance is in each section. Report each as `[x]` with its evidence, `[ ]` open, `[~]` partial.

---

## 7. What is already verified on this host — do not re-derive it

**7.1 Toolchain and build.** `go` 1.27.2 is at `~/.local/go/bin` and `cargo`/`rustc` 1.98.1 at `~/.cargo/bin`;
**only `scripts.sh`'s `export PATH=/tmp/go/bin` is stale** (that directory does not exist — tmpfs). No installs
are needed. `cd chain && go build -o ../bin/arena .` → 49 MB in 24 s; `cd frost && cargo build --release` →
`bin/arena-frost` (659 KB — `chain/frost.go` resolves it **next to** the `arena` binary, so copy it to `bin/`);
`cd web && npm ci && npm run build` → `web/dist`.

**7.2 The identities that matter.** `127.0.0.1:3338` **is** `mint.playday.it` (identical mint pubkey
`03bc3696e06b4aed318f74ff637cbcd13d77b7ea101babd9a1268516e7b45b817f`), and `relay.playday.it` is the same relay
as the local one on `:7777`. So the chain's `-mint` default already matches the app's escrow mint.

**7.3 Three copies of this protocol exist here.** (a) **Canonical — work here:** `~/work/arena-merged-ref`,
`feat/auctions-merged-protocol` @ `3379305`, origin `maxime-tt`. (b) **A divergent publication — leave alone:**
`~/work/arena-integration`, origin the ngit relay; `main` = upstream v0.4.2, `integration/auctions` = `85afee1`;
it does **not** contain the canonical commits and its `chain/verdict.go`, `chain/verdictpublish.go`,
`chain/nostr.go` differ. (c) **An older, different thing:** the retired auctions MVP demo (`auctions-simplify` →
`~/work/arena-demo-runtime/bin/poc`, unit `auctions-mvp-demo.service` on `:8080`) — not this protocol.

**7.4 It is deployed.** `arena-chain.service` — a systemd **user** unit, enabled, `Linger=yes`,
`Restart=on-failure`, **no `-demo-controls`** — runs
`bin/arena gateway -root run/chain -static web/dist -addr 127.0.0.1:8090 -mint http://127.0.0.1:3338 -relay wss://relay.playday.it`,
with the four validators on p2p 2665x-2668x, rpc 2667x, http 7101-7104. `:8080` is the retired MVP demo;
`:3338` is the mint; the gateway's default `:8080` therefore needs overriding.

**7.5 What was proven end to end.** The Go suite **113/113**; the acceptance suite **64 passed / 1 failed** on
`reset → start → test` (the one failure is §3's latency); kind-**1447** commitments and kind-**1445** verdicts
verified **on the relay** (e.g. `["height","28"]` + `app_hash` + `time`; `outcome=reserve_not_met`); and real
test-sat refunds and payouts at the mint — FROST 19-55 ms, mint swaps 55-107 ms, *"every escrow is settled at the
mint (nothing stranded)"*, `3000 minted = 3000 held`.

**7.6 The running deployment's keys** (they change on every `arena init`, which is §4's whole point): FROST group
key `03be47f12cc26f63cedb617ecc5dae10485aab91a63bd7ba808ae7c4f23e853da4`, keyset
`0102b930f4dc2d6a8cb29b56e30d3e16436337859f54b77849ad1a1297be2880a1`.

---

## 8. RULINGS (owner, 2026-11-17) — all four answered, plus one measurement that changes the answer

1. **Block trigger — RULED: prompt.** *"needs to be prompt, 1 minute is too long for waiting for confirmation of
   a bid UI side, should be ASAP after the chain confirmation / consensus, max 1-2s with no network delay."*
   So: a tx entering a mempool must produce a block within ~1-2 s, and a bid's confirmation is the **block
   commit**, never the commitment cadence (§3, §5).
2. **Params event — RULED: a new stored kind.** Published on change and on the cadence, carrying
   `params_version`, with the consistency rule of §4. The commitment stays a pure `(height, app_hash, time)`
   anchor.
3. **The heartbeat — RULED: ephemeral** (NIP-01 `20000-29999`), published unconditionally and as often as the
   ticker allows, with a dropped pulse treated as a non-event. Full reasoning and the three corrections it
   carries in §8.1 below.
4. **The suite's bid-commit wait — RULED: do not lengthen it.** §3 is the defect; a client waiting on a
   heartbeat for its own bid is a design error. §5 corrected accordingly.
5. **Landing — RULED: push.** `d7s2/e2e-suite-currency` (`738413c`) is now on `maxime-tt` and is the base for E.

### 8.1 The heartbeat is EPHEMERAL — RULED, with the reasoning that settles it

**Owner's ruling (2026-11-17), verbatim in substance:** *"this is a heartbeat, and heartbeats are ephemeral.
Your observation of the relay where it says no one was listening — that's just a consequence of how the relay
decided to implement it. It should be published anyway. The relay might drop the event if there are no
listeners, but that's not a problem. What we want is listeners — notably the client app — to subscribe to the
relay and capture the heartbeat events from the chain. And then we can publish those heartbeat events as
frequently as we want."* And separately: *"I would still post the TX confirmations, or the block commits, through
normal events, because that's the confirmation of a bid event."*

**So: the tick is an ephemeral kind. A dropped pulse when nobody is listening is a non-event, not a failure.**
Publish it unconditionally and as often as the ticker allows; a subscriber that is connected sees every tick, and
one that is not simply misses ticks it could not have used anyway.

**Corrections this ruling carries (three, all the owner's):**
1. **`nak serve` is the in-memory relay; khatru is the relay inside the Plebeian Market repository** — the one
   this deployment runs. My earlier note conflated them, and the chain's comment attributes the behaviour to the
   wrong one of the two. (Also: the repo is **PlebeianApp**'s, not "PlebeianTech"; the NIP-11 `software` string
   is what the relay reports, and the relay's own name is *"Plebeian Market Playday Relay"*.)
2. **A replaceable kind is `10000-19999` in NIP-01** — the owner's correction to my `10000-3999`.
3. **Replaceable is nevertheless the wrong shape here**, and the measurement is not an argument against
   ephemeral: *"mute: no one was listening for this"* is **this relay's implementation choice** (it drops an
   ephemeral event with no registered listener), not a property of ephemeral events. The requirement is that the
   chain **publishes regardless**, and that the client **subscribes**; a missed tick is not a lost fact.

**What this means for the work (§1):**
- publish the tick as an **ephemeral kind** (NIP-01 `20000-29999`), signed and roster-gated like every other
  event, carrying at least `{height, time, app_hash}` so a subscriber can place the tick on the chain;
- **ignore a publish failure caused by having no listeners** — do not retry it, do not log it as an error, and do
  not let it gate anything. (Distinguish it from a real transport failure, which should still be visible.)
- **no minimum gap and no storage argument** — the heartbeat may fire as often as the ticker allows (§1.6 is
  withdrawn; the height-moved condition may fire every tick);
- the **kind map's range test must be amended deliberately** (`TestKindMapIsRegularRange` pins the auction series
  to `1000-9999`); an ephemeral kind is outside that range by design, so the test needs an explicit, documented
  exception rather than being loosened silently. The owner's rationale for the series ("All are REGULAR kinds …
  because an ephemeral kind would silently drop auction traffic") applies to **auction traffic** — it does not
  apply to a heartbeat, whose loss costs nothing.
- **the anchor stays stored and regular (`1447`)**: the *rules* may never rest on a pulse, and `1447` remains what
  proves a chain of time. The ephemeral tick is the fast clock; the commitment is the proof.
- **a bid's confirmation is a normal, stored event** — the block commit of the bid event — and is never carried
  by the heartbeat.

**One app-side dependency, unchanged:** the market read dedupes by `(validator, height, app_hash)` with **no
`time` in the key**, so ticks at an unchanged height would collapse and the newest `time` lost. With an ephemeral
tick that matters *more*, not less, because several ticks per height are expected. That fix is market-side and is
recorded in the market plan.

---

## 9. Hard rules

- **Do not touch the market repo:** `~/work/market`, `~/work/wt-union-1420`, `~/work/wt-e2e`, `~/work/wt-key-prov`
  all belong to a live session.
- **One writer per tree:** work in your own worktree off the canonical clone (§0).
- **Never push to `main`**, and never force-push. Push branches to `maxime-tt`.
- **Do not re-init the chain root once the app is live** (`arena init` regenerates the FROST group key, which
  would orphan every escrow the app has locked). Use `-if-needed` if you must re-run it.
- **`-demo-controls` is for the suite only** — it exposes an unauthenticated validator stop/start route and must
  never be on a deployment that matters.
- **If you cannot find something, say so.** "Not present on this host" is a valid, useful answer.

---

## 10. Amendments

Append here (with the commit sha) whenever the contract moves. Quote the rule you are changing, say what you
measured, and record the deviation rather than making it silently.

### 10.1 — 2026-11-17, branch `feat/validator-workstreams` (base `738413c`)

Code: `1ef429c` (A+D), `3f51340` + `c97130b` (B+C), `ac0c6a6` + `d39fdc8` (broadcast
classification and its bound), `1870243` (the client lock margin), merges `144efd2` and `d7b8c1b`,
`47780b4`, `ab79d4d` + `328ce53` (acceptance harness). Pushed to `maxime-tt` as
`feat/validator-workstreams` (HEAD `328ce53`). Go suite: **113 pass / 0 skip / 0 fail** at the base
and **144 pass / 0 skip / 0 fail** on the branch (`go test -count=1 -v ./...` with
`ARENA_TEST_MINT` and `NAK_BINARY` set).

**Kind map.** §7's rule is *"Regular kinds only. Never the NIP-01 ephemeral range"*,
pinned by `TestKindMapIsRegularRange`. §8.1/§8.3 rule the heartbeat ephemeral, so
the map now carries `params = 1448` (stored, regular) and `state_pulse = 21447`
(**ephemeral**, the fast clock), and 1447 stays the stored anchor that proves a
chain of time. Deviation: `AuctionKinds` contains one kind outside 1000–9999; the
test names it as an explicit, documented exception instead of skipping it in a
blanket loop, and `TestNoScatteredKindLiterals` gained a second literal class for
the five-digit number.

**Commitment gate.** §1.4's *"Retire `StateCommitEvery` as the gate"*: the gate is
now `publishedVerdict || first pass || height != lastCommitHeight ||
now-lastCommitTime >= MaxInterval` (+ params needing an anchor), and both
`lastCommitHeight` and `lastCommitTime` are recorded only on success.
`StateCommitEvery` (100) survives as the **params-event cadence** — the "else keep
it with a comment" branch of §1.4. New `-commit-max-interval` flag (node and
gateway), default `StateCommitMaxInterval = 10s`.

**Params event.** §8.2 leaves the form to us; chosen: kind **1448**, schema
`arena.params.v1`, published on change and at the `StateCommitEvery` cadence,
anchored to the **same `(height, app_hash)`** as the commitment published in the
same pass. `params_version` is the **sha256 content digest of the canonical
`Params` JSON**, not a counter: committed state has no counter to bump, and a
digest is what lets a client compare the terms it trusts against the commitment it
trusts. Every §4 term is carried (GroupKey, MintURL, KeysetID, Keys,
SettlementSafetySec, BidToConsensusLatencySec, MinWindowSec, MaxWindowSec,
MinDurationSec, MaxDurationSec, MaxProofs, Threshold, Validators).

**Block bound = ≤2 s, fixed by fan-out, not by the empty-block interval.** §3's
"a pending tx should trigger a block promptly, or the design must state the
heartbeat latency". Measured in CometBFT v1.0.1: `handleTxsAvailable`
(`internal/consensus/state.go:1019-1040`) fires on the **local** `TxsAvailable`
channel, which `EnableTxsAvailable` only wires when `WaitForTxs()`
(`node/setup.go:307-308`), and the mempool reactor's outbound gossip is blocked
while a node is catching up (`mempool/reactor.go:198-206`). So a tx in a
non-proposer's mempool waits for that validator's turn — up to
`CreateEmptyBlocksInterval` (60 s), which is the measured 20 s+ stall. Fix: the
observer's `RPCSubmitter` and `/api/tx` both fan the submit out to **all four**
validators' RPCs, so the tx reaches the proposer's own mempool and the block lands
within `TimeoutCommit` (300 ms) + one round ⇒ documented bound **≤ 2 s**.
`CreateEmptyBlocksInterval` is deliberately **unchanged**: the acceptance suite
asserts an idle chain makes no blocks.

**`/api/tx`.** §3's *"must not report ok on a relay publish alone"*: `ok:true` now
means at least one validator took the tx into its mempool, a hash is **always**
returned (the RPC's, else the locally computed CometBFT tx hash — sha256
upper-hex), the relay publish is best effort, no validator reachable ⇒ 503, a
terminal `CheckTx rejected` ⇒ 400.

**Restart-proof ingest.** §2. New durable cursor at
`<home>/data/relay-cursor.json`, keyed by relay URL, atomic and monotonic, advanced
only when everything at or before the position is settled — a queued or in-flight
event **holds it back** so a crash cannot resume past it. A transient refusal
(`broadcast rejected:` — where CometBFT's `endpoint is closed while node is
catching up` arrives) is retried by a worker at 250 ms→5 s backoff; a
`CheckTx rejected` is terminal and is dropped and settled past. Residual, stated
not hidden: `Advance` is monotonic, so if a relay ever delivered a **newer** event
before an older one *and* the cursor had already advanced to the newer one, only a
rewind could recover the older one; within one relay the `since` replay is
ascending by `created_at`, so that is an out-of-order corner, not the measured
defect.

**Found while writing the acceptance probe — not in the handover.**
`supervisor.start` hardcoded `node -root … -i N`, so a validator restarted through
`/api/admin/validator/N/start` (the suite's own path) came back with **no `-relay`
at all**: no observer, no verdict publisher, no commitments, no params, no pulse.
The suite's "V4 catch-up" step only checks the block height, so it never noticed.
The argv is now built once (`nodeArgs`) and both the initial start and the restart
use it; `TestSupervisorRestartKeepsRelayFlags` pins it.

**Two more findings, both exposed by running the acceptance suite rather than the unit tests.**

1. **A stale relay's history was retried forever.** CometBFT delivers an application `CheckTx`
   rejection inside the broadcast RPC **error object** (`mempool/errors.go:42` →
   `"tx %X is invalid: code=%d, …"`, wrapped by `rpc/core/mempool.go:70`), and the observer
   classified every error object as transient. Measured: a dead event retried from 16:00:24 to
   16:00:47 at the 5 s cap with `log='locktime below the floor for this lot'`, and the FIFO queue
   head starved everything behind it. Now `appRejectionCode(message) != 0` ⇒ an application
   answer, and application answers are **bounded** (`maxAppRetries = 5`, ≈3.75 s of backoff) while
   a transport/readiness refusal stays unbounded. Bounding rather than allowlisting matters: a
   bid published *before its create's block commits* is rejected with `unknown auction`
   (`app.go:658`) or `update must reference the auction root` (`app.go:565`) and succeeds one
   block later — dropping those on sight would have silently lost the bid, which is the loss
   workstream B exists to prevent.

2. **The client's locktime could not clear the chain's floor for an in-window anti-snipe bid.**
   `minLocktime` is evaluated against the **block** time (`chain/app.go:617-625`), and
   `BidToConsensusLatencySec` is the allowance for the gap between the bidder's clock and that
   block. `web/src/lib/arena.js` derived the lock from its **own** clock, so an anti-snipe bid
   inside the window locked at `client_now + window + safety + latency` against a floor of
   `block_now + window + safety + latency` — valid only if `client_now >= block_now`, which never
   holds because the block is produced after the signature. Measured live: locktime
   `1794932210` against a floor of `1794932213` (block time `1794931238`); `CheckTx` admitted the
   bid, the block included it, the transition rejected it, and it never appeared in the state, so
   the client polled until it timed out. This is the *same symptom* §3 records as latency, with a
   second, deterministic cause: a **fixed** lot, or an anti-snipe lot whose end is further away
   than `window + latency`, already cleared the floor exactly, which is why only an in-window
   anti-snipe bid failed. Fixed in the client by estimating the admitting block as
   `now + latency` (spec §2.3: no maximum lock time), extracted as `minBidLocktime` and pinned by
   `web/test/bid-locktime.mjs`. **Market-side consequence, recorded not fixed (§9):** any client
   that derives the lock from its own clock has the same defect — the market app must estimate the
   block time the same way before it locks an anti-snipe bid.

**Status: green, live.** `scripts/acceptance-validator-workstreams.sh` on the branch ran the
acceptance suite against a fresh root (`run/chain-e2e`, never `run/chain`) with a local empty
relay, `-demo-controls`, on `:8095` (`:8080` is the retired MVP demo):

- `tests/probe-restart-ingest.mjs` — **5 passed / 0 failed**: a tx handed to `/api/tx` commits in
  **1209 ms** (bound ≤2 s), and an event published to the relay while **all four validators are
  down** is committed after the restart with no client retry.
- `tests/e2e.mjs` — **RESULT: 65 passed, 0 failed** (the handover's own baseline was 64/1), which
  includes step 5/9 (a validator stopped and restarted mid-auction; the lot closes on time and the
  payout is pushed), step 8 (the anti-snipe bid commits and resets the clock to 60 s), and [C]
  conservation (`3000 minted = 3000 held`, every escrow settled at the mint).
- Go suite **144 pass / 0 skip / 0 fail** on the branch (base 113); `web` `npm test` green,
  including the new locktime test.

Not run, and stated as such: §2's acceptance 2 in its literal form (a `systemctl --user restart
arena-chain.service` mid-auction) — the unit runs the *deployment's* root and ports, so restarting
it mid-run cannot restart the chain under test; the property it names is covered by the probe
(all four validators restart mid-flow and the missed window is re-ingested) and by the suite's
validator-restart steps.

Harness corrections found by running it, all recorded in the commit: the suite must be run from
the branch's own tree (it imports `../web/src/lib/arena.js`, so the canonical clone's copy tests
the canonical clone's *client*), and a fresh root against a shared relay replays that relay's
whole history before this run's events, so the run uses an empty local `nak serve`.
