package main

// Tests for the V4V DUST DEFERRAL WITH ACCUMULATION rule (R1-R5, spec §6): a
// row is paid only what a leg owes it on the bidder's cumulative position, and
// only when that is >= the mint's dust floor; otherwise the row is omitted and
// its sats stay with the seller. The eight rows of the shared fixture table are
// asserted one by one, plus the security property the chain alone enforces: a
// template that pays a pro-rata of the delta instead of the make-up, or omits a
// row whose owed share is >= the floor, is REFUSED.

import (
	"fmt"
	"strings"
	"testing"
)

// v4vFixtureRows builds and canonicalises a committed split from simple rows,
// exactly as a create would, so the tests exercise the same ordering the chain
// stores.
func v4vFixtureRows(t *testing.T, rows ...SplitRow) []CommittedSplitRow {
	t.Helper()
	out, err := validateV4VSplit(rows)
	if err != nil {
		t.Fatalf("fixture split invalid: %v", err)
	}
	return out
}

// v4vFixtureKeys is a full powers-of-two keyset (values are never used by the
// split arithmetic, only the amount strings are).
func v4vFixtureKeys() map[string]string {
	keys := map[string]string{}
	for _, d := range []int64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512} {
		keys[fmt.Sprint(d)] = sellerWalletKey()
	}
	return keys
}

// v4vOutsTemplate turns a splitOut list into a settle template, exactly the
// shape admission compares against: one P2PK output per line item.
func v4vOutsTemplate(keyset string, outs []splitOut) sigAllSignedTemplate {
	var to []sigAllTemplateOutput
	for i, o := range outs {
		to = append(to, mkOut(o.Recipient, o.Amount, i, keyset, "fx"))
	}
	return sigAllSignedTemplate{Outputs: to}
}

// v4vSumByRecipient totals a splitOut list per (lower-cased) recipient.
func v4vSumByRecipient(outs []splitOut) map[string]int64 {
	m := map[string]int64{}
	for _, o := range outs {
		m[strings.ToLower(o.Recipient)] += o.Amount
	}
	return m
}

// v4vReplayPaid replays the R2/R4 accumulation rule over a bidder's ordered
// prior legs, exactly as the app derives alreadyPaid by replaying its
// admissions. It must equal the sats the chain reads back from the committed
// settle templates -- that equality is R6.
func v4vReplayPaid(split []CommittedSplitRow, legs []int64, floor int64) map[string]int64 {
	paid := map[string]int64{}
	var pos int64
	for _, delta := range legs {
		pos += delta
		remaining := delta
		for _, row := range split {
			if row.Role == roleLightning {
				continue
			}
			key := strings.ToLower(row.RecipientPubkey)
			owed := v4vRowOwed(pos, row.AllocationBps, paid[key])
			if owed < floor {
				continue
			}
			pay := owed
			if pay > remaining {
				pay = remaining
			}
			if pay <= 0 {
				continue
			}
			remaining -= pay
			paid[key] += pay
		}
	}
	return paid
}

// TestV4VDustAccumulationFixtureTable is the shared fixture table, row by row.
// For each row it asserts what THIS leg pays each recipient (0 = the row is
// omitted) and that the outputs sum to the leg's escrow exactly, then proves
// that same output set is what admission accepts.
func TestV4VDustAccumulationFixtureTable(t *testing.T) {
	r1, r2 := realPub(t, 21), realPub(t, 22)
	keys := v4vFixtureKeys()
	seller := sellerWalletKey()
	rows100 := []SplitRow{splitRow("v4v", r1, 100), splitRow("v4v", r2, 200)}

	type tc struct {
		name        string
		rows        []SplitRow
		priorLegs   []int64 // this bidder's earlier deltas on the lot, in order
		alreadyPaid map[string]int64
		delta       int64
		position    int64
		floor       int64
		paid        map[string]int64 // expected sats paid by THIS leg, keyed by recipient
	}
	cases := []tc{
		{"1 sub-floor share is deferred", []SplitRow{splitRow("v4v", r1, 500)}, nil, map[string]int64{}, 20, 20, 2, map[string]int64{}},
		{"2 second leg makes up the share", []SplitRow{splitRow("v4v", r1, 500)}, []int64{20}, map[string]int64{r1: 0}, 20, 40, 2, map[string]int64{r1: 2}},
		{"3 make-up still sub-floor is inherited", []SplitRow{splitRow("v4v", r1, 500)}, []int64{20, 20}, map[string]int64{r1: 2}, 20, 60, 2, map[string]int64{}},
		{"4 make-up lands and is paid", []SplitRow{splitRow("v4v", r1, 500)}, []int64{20, 20, 20}, map[string]int64{r1: 2}, 20, 80, 2, map[string]int64{r1: 2}},
		{"5 make-up capped at the leg escrow", []SplitRow{splitRow("v4v", r1, 5000)}, []int64{2, 2, 2, 2}, map[string]int64{}, 2, 10, 5, map[string]int64{r1: 2}},
		{"6 two rows paid on a fresh lead", rows100, nil, map[string]int64{}, 1000, 1000, 1, map[string]int64{r1: 10, r2: 20}},
		{"7 both rows already whole, raise defers", rows100, []int64{1000}, map[string]int64{r1: 10, r2: 20}, 20, 1020, 1, map[string]int64{}},
		{"8 fresh lead pays the full amount", rows100, nil, map[string]int64{}, 1020, 1020, 1, map[string]int64{r1: 10, r2: 20}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			split := v4vFixtureRows(t, c.rows...)
			paid := map[string]int64{}
			for k, v := range c.alreadyPaid {
				paid[strings.ToLower(k)] = v
			}
			// R4/R6: replaying the prior legs must reproduce the fixture's
			// alreadyPaid column exactly.
			replayed := v4vReplayPaid(split, c.priorLegs, c.floor)
			for _, row := range split {
				key := strings.ToLower(row.RecipientPubkey)
				if replayed[key] != paid[key] {
					t.Fatalf("replaying prior legs gives alreadyPaid %d for %s, fixture says %d", replayed[key], key, paid[key])
				}
			}
			au := &Auction{SellerWallet: seller, V4VSplit: split}
			outs, err := splitSats(seller, split, c.position, c.delta, paid, c.floor, keys)
			if err != nil {
				t.Fatalf("splitSats: %v", err)
			}
			got := v4vSumByRecipient(outs)
			for _, row := range split {
				key := strings.ToLower(row.RecipientPubkey)
				if got[key] != c.paid[key] {
					t.Fatalf("row %s (bps %d): paid %d, want %d (all %+v)", row.RecipientPubkey, row.AllocationBps, got[key], c.paid[key], outs)
				}
			}
			var sum int64
			for _, o := range outs {
				sum += o.Amount
			}
			if sum != c.delta {
				t.Fatalf("outputs sum to %d, want this leg's escrow %d (all %+v)", sum, c.delta, outs)
			}
			// The same output set is what consensus admits; a deviation is a
			// refusal, exercised by the security tests below.
			tpl := v4vOutsTemplate("ks", outs)
			if err := settleMatchesSplit(au, c.position, c.delta, paid, c.floor, tpl, "ks", keys); err != nil {
				t.Fatalf("the fixture's own template must be admitted: %v", err)
			}
		})
	}
}

// A template that pays a PRO-RATA OF THE DELTA instead of the make-up is
// refused: on a position of 100 the 50% row is owed 50 - 45 = 5, so paying the
// delta's 10 (what the row "earns" this leg) shorts the seller and is refused.
func TestV4VProRataOfDeltaIsNotAMakeUp(t *testing.T) {
	r1 := realPub(t, 21)
	keys := v4vFixtureKeys()
	seller := sellerWalletKey()
	split := v4vFixtureRows(t, splitRow("v4v", r1, 5000))
	au := &Auction{SellerWallet: seller, V4VSplit: split}
	paid := map[string]int64{strings.ToLower(r1): 45}

	good, err := splitSats(seller, split, 100, 20, paid, 1, keys)
	if err != nil {
		t.Fatalf("splitSats: %v", err)
	}
	if v4vSumByRecipient(good)[strings.ToLower(r1)] != 5 {
		t.Fatalf("the make-up must be 5 sats, got %+v", good)
	}
	if err := settleMatchesSplit(au, 100, 20, paid, 1, v4vOutsTemplate("ks", good), "ks", keys); err != nil {
		t.Fatalf("the make-up template must be admitted: %v", err)
	}

	// A pro-rata of the 20-sat delta (10) is not the 5-sat make-up.
	proRata := v4vOutsTemplate("ks", []splitOut{{Recipient: r1, Amount: 10}, {Recipient: seller, Amount: 10}})
	err = settleMatchesSplit(au, 100, 20, paid, 1, proRata, "ks", keys)
	if err == nil || !strings.Contains(err.Error(), "not a make-up") {
		t.Fatalf("a pro-rata of the delta must be refused, got %v", err)
	}
}

// A template that OMITS a row whose owed share is >= the floor is refused; the
// exact make-up is admitted. This is the security property: the chain is the
// only thing that can stop a bidder shorting a recipient.
func TestV4VOmittedPayableRowRefused(t *testing.T) {
	r1 := realPub(t, 21)
	keys := v4vFixtureKeys()
	seller := sellerWalletKey()
	split := v4vFixtureRows(t, splitRow("v4v", r1, 500))
	au := &Auction{SellerWallet: seller, V4VSplit: split}
	paid := map[string]int64{strings.ToLower(r1): 2}

	// position 80: the row is owed floor(80*500/10000) - 2 = 2 >= floor 2.
	good, err := splitSats(seller, split, 80, 20, paid, 2, keys)
	if err != nil {
		t.Fatalf("splitSats: %v", err)
	}
	if err := settleMatchesSplit(au, 80, 20, paid, 2, v4vOutsTemplate("ks", good), "ks", keys); err != nil {
		t.Fatalf("the exact make-up must be admitted: %v", err)
	}

	// A seller-only template omits the payable row.
	omit := v4vOutsTemplate("ks", []splitOut{{Recipient: seller, Amount: 20}})
	err = settleMatchesSplit(au, 80, 20, paid, 2, omit, "ks", keys)
	if err == nil || !strings.Contains(err.Error(), "omits the v4v row") {
		t.Fatalf("a template that omits a payable row must be refused, got %v", err)
	}
}

// A FRESH LEAD (R3) pays the full floor(position*bps/10000) of its own
// position: the dethroned bidder's legs are outbid, so his alreadyPaid
// collapses to 0 exactly when his funds are refunded.
func TestV4VFreshLeadPaysFullAfterDethrone(t *testing.T) {
	rows := []SplitRow{splitRow("v4v", realPub(t, 21), 100), splitRow("v4v", realPub(t, 22), 200)}
	a, m, id, _ := v4vCreateApp(t, rows)
	recipients := a.st.Auctions[id].V4VSplit
	alice, bob := newBidder(t), newBidder(t)

	evA, _ := v4vBid(t, a, m, alice, id, 1000, "a0", nil, nil)
	if err := a.st.applyBid(evA, tNow, 11, true, true); err != nil {
		t.Fatalf("the lead was refused: %v", err)
	}
	// Bob dethrones Alice over the 2% floor (1000 -> 1020).
	evB, _ := v4vBid(t, a, m, bob, id, 1020, "b0", nil, nil)
	if err := a.st.applyBid(evB, tNow, 12, true, true); err != nil {
		t.Fatalf("the fresh lead was refused: %v", err)
	}
	if got := v4vAlreadyPaid(a.st.Auctions[id], a.st.Bids, alice.pub); len(got) != 0 {
		t.Fatalf("a dethroned bidder's legs must drop out (R3), got %v", got)
	}
	position, paid := a.st.v4vLegContext(a.st.Auctions[id], a.st.Bids[evB.ID])
	if position != 1020 || len(paid) != 0 {
		t.Fatalf("fresh lead context = (position %d, paid %v), want (1020, {})", position, paid)
	}
	tpl := a.st.Bids[evB.ID].OutcomeTemplates.Settle
	for _, row := range recipients {
		want := row.AllocationBps * 1020 / v4vTotalBps
		if got := v4vTemplateRowAmount(tpl.Outputs, row.RecipientPubkey); got != want {
			t.Fatalf("the fresh lead must pay the full %d to %s, got %d", want, row.RecipientPubkey, got)
		}
	}
}

// The settle/sign path applies the same deferral: a leg whose cumulative
// position owes a row nothing more is signed with the row omitted, not refused.
func TestV4VSettlePathDefersInsteadOfErroring(t *testing.T) {
	rows := []SplitRow{splitRow("v4v", realPub(t, 21), 100), splitRow("v4v", realPub(t, 22), 200)}
	a, m, id, _ := v4vCreateApp(t, rows)
	recipients := a.st.Auctions[id].V4VSplit
	alice := newBidder(t)

	ev1, _ := v4vBid(t, a, m, alice, id, 1000, "d0", nil, nil)
	if err := a.st.applyBid(ev1, tNow, 11, true, true); err != nil {
		t.Fatalf("lead refused: %v", err)
	}
	// A 20-sat raise: position 1020, both rows already whole -> owed 0.
	ev2, _ := v4vBid(t, a, m, alice, id, 20, "d1", nil, nil)
	if err := a.st.applyBid(ev2, tNow, 12, true, true); err != nil {
		t.Fatalf("the deferred raise must be admitted: %v", err)
	}
	finalize(t, a, 13, tNow+101) // close: both legs won

	tpl, outs, err := a.st.settlementOutputs(a.st.Bids[ev2.ID], "settle")
	if err != nil {
		t.Fatalf("the settle path must not error on a deferred row: %v", err)
	}
	var sum int64
	for i, o := range outs {
		sum += o.Amount
		for _, row := range recipients {
			if strictTemplateOutput(tpl.Outputs[i].Secret, row.RecipientPubkey) == nil {
				t.Fatalf("a deferred row must not be a settle output: %+v", o)
			}
		}
	}
	if sum != 20 {
		t.Fatalf("the deferred raise must pay the seller its whole 20, got %d", sum)
	}
}
