package main

// Value-for-value (V4V) payout splits for the auctions protocol (spec §6).
//
// WHAT THIS IS. V4V in the market repo is a seller-configured list of payout
// recipients, each with a share, that a buyer's payment also pays (a NIP-57
// zap-split heritage; see notes/12-v4v-in-market.md). On the market's master it
// is Lightning-only and absent from auctions. The multiparty auction wire
// profile (docs/protocol/auction-multiparty-v1.md) proposes an escrow-committed
// payout schedule with integer basis points and a seller remainder; that
// profile is Proposed and implementation-prohibited as a production wire format,
// but the owner has authorised implementing the SPLIT CONCEPT here (spec §6).
//
// WHAT THIS FILE DOES. It gives an auction create payload an OPTIONAL `v4vSplit`:
// rows {role, recipientPubkey, allocationBps} where role is exactly "validator"
// or "v4v", plus {role: "lightning", recipientPubkey (x-only identity),
// destination, allocationBps} rows. A lightning row's recipient is the
// recipient's 64-hex x-only identity (the 1454 receipt's authorship check
// compares against it), NOT a usable P2PK lock key. The split is
// validated strictly, stored IMMUTABLY on the auction (a money field, spec §8),
// and reproduced EXACTLY by the bidder's pre-signed SETTLE template. The chain
// verifies the template's outputs against the committed split at admission
// (verifySigAllBidTemplates, sigall.go). A `lightning` row is NEVER a template
// output: its share falls to the seller remainder (the custody model). A REFUND
// template stays bidder-only and MUST NOT pay a V4V row (spec §6).
//
// WHAT THE MINT DOES AND DOES NOT ENFORCE (spec §1.3 — do not overclaim). The
// mint knows NOTHING about V4V. SIG_ALL makes it commit to concat(input
// secret||C) then concat(str(amount)||B_); there is no recipient in the signed
// message and the mint has no concept of seller, validator or v4v recipient. So
// "the money can only reach the committed rows" is delivered by (a) the bidder
// honestly pre-signing a settle template whose outputs ARE the split, and (b)
// this consensus admission rule refusing any template that is not exactly the
// committed split. It is a PROTOCOL rule, not a mint rule. The templates are
// public, so a seller can verify the committed destinations before shipping.
// Not preventable by the mint; provable against the chain's own record.
//
// WHAT IT DELIBERATELY IS NOT. No Lightning zap fan-out, no seller wallet
// automation, no mutable split, no per-product shares, no validator payout
// machinery beyond a plain row. The split is a committed escrow payout schedule.

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// v4vTotalBps is the whole. A split allocates at most this much; the seller
// keeps v4vTotalBps - sum(allocationBps). 10000 bps = the entire bid. The
// seller remainder is DERIVED, never stored: seller_remainder_bps =
// 10000 - sum(allocationBps) (spec §6).
const v4vTotalBps = 10000

const (
	roleValidator = "validator" // paid row for a contracted validator (may be 0 bps)
	roleV4V       = "v4v"       // value-for-value recipient (must be > 0 bps)
	// roleLightning is a Lightning-destination row (spec §6, DESIGN-v4v-
	// lightning-destination-and-receipt.md). It is a CUSTODIAL obligation, not
	// a P2PK payout: it names the recipient's x-only IDENTITY (64-hex, no 02/03
	// prefix -- not a usable P2PK lock key) and a `destination` (a lud16 address
	// or an LNURL) the seller owes the sats to, and it is NEVER a template
	// output -- its share falls to the seller remainder, and the seller
	// discharges the obligation off-chain (must be > 0 bps).
	roleLightning = "lightning"
)

// SplitRow is one row of the optional V4V payout schedule in a create payload.
//
// AllocationBps is a json.Number rather than an int64 so that a NON-INTEGER
// ("12.5") can be refused BY NAME (v4v_split_bps_not_integer) instead of
// collapsing into a generic "bad create content". The value must already be a
// whole number; no normalisation is performed beyond trimming the role and
// lower-casing the recipient.
type SplitRow struct {
	Role            string      `json:"role"`
	RecipientPubkey string      `json:"recipientPubkey"`
	AllocationBps   json.Number `json:"allocationBps"`
	// Destination is the committed Lightning destination (a lud16 address or an
	// LNURL) of a `lightning` row. It is REQUIRED on a lightning row and MUST be
	// empty on every other role: a lightning row is custodial, so it names where
	// the seller owes the sats instead of a P2PK lock key.
	Destination string `json:"destination,omitempty"`
}

// CommittedSplitRow is a validated split row as stored immutably on the auction.
// AllocationBps is an integer basis-point share. A payable row's RecipientPubkey
// is its compressed P2PK key; a `lightning` row's is the recipient's 64-hex
// X-ONLY identity (never a P2PK lock), and only a `lightning` row carries a
// Destination. Because splitEqual compares rows as whole structs, both the
// identity and the destination are part of "the split is immutable" (spec §8).
type CommittedSplitRow struct {
	Role            string `json:"role"`
	RecipientPubkey string `json:"recipientPubkey"`
	AllocationBps   int64  `json:"allocationBps"`
	Destination     string `json:"destination,omitempty"`
}

// roleRank fixes the canonical order: every validator row before every v4v row,
// and every lightning row last (the multiparty profile's "order validator <
// v4v", extended with lightning after it). This is what "same order" means when
// the settle template is checked against the committed split. A lightning row
// never becomes a template output, so its rank only pins the canonical form the
// immutability check compares on.
func roleRank(role string) int {
	switch role {
	case roleValidator:
		return 0
	case roleV4V:
		return 1
	case roleLightning:
		return 2
	}
	return 3
}

// parseBps reads an integer basis-point count from a JSON number literal. It
// returns an error for anything that is not a whole non-negative integer
// (fractions, exponent notation, empty). A leading minus is accepted here so a
// negative value is reported as OUT OF RANGE (v4v_split_bps_out_of_range), not
// as a malformed integer -- the two are different mistakes and are named
// differently so a rejection is diagnosable.
func parseBps(n json.Number) (int64, error) {
	s := n.String()
	neg := false
	if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	}
	if s == "" {
		return 0, errors.New("empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("not a whole number")
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if neg {
		v = -v
	}
	return v, nil
}

// validateV4VSplit strictly validates a create payload's split and returns its
// canonical (normalised, ordered) form, or a NAMED error. Rules, each with its
// own error name so a refusal is diagnosable (spec §6):
//
//   - role set is exactly {validator, v4v, lightning}        v4v_split_role_unknown
//   - a payable row's recipient is a compressed key          v4v_split_recipient_invalid
//   - allocationBps is a whole number                        v4v_split_bps_not_integer
//   - validator bps in 0..10000, v4v/lightning in 1..10000   v4v_split_bps_out_of_range
//   - recipient IDENTITIES are globally unique (by x)        v4v_split_duplicate_recipient
//   - sum(allocationBps) <= 10000                            v4v_split_total_exceeds_10000
//
// A `lightning` row is a CUSTODIAL obligation, not a P2PK payout, and is held to
// its own shape instead of the payable-recipient rule above:
//
//   - it MUST carry a destination and the recipient's       v4v_split_destination_missing
//     x-only identity, and NO compressed P2PK key           v4v_split_recipient_invalid
//     v4v_split_lightning_key_present
//   - its destinations are unique across lightning rows      v4v_split_duplicate_destination
//   - no other role may carry a destination                  v4v_split_destination_unexpected
//
// Uniqueness is by X-COORDINATE across ALL rows: a payable row's compressed key
// and a lightning row's x-only identity are compared with the 02/03 prefix
// stripped, so one identity cannot occupy both a v4v row and a lightning row.
//
// An empty (or absent) split is allowed and means "no split": the auction is a
// plain seller-only escrow. The seller remainder is derived; it is 0 exactly
// when sum == 10000.
func validateV4VSplit(rows []SplitRow) ([]CommittedSplitRow, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	out := make([]CommittedSplitRow, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	seenDestination := make(map[string]bool, len(rows))
	var total int64
	for i, r := range rows {
		role := strings.TrimSpace(r.Role)
		if role != roleValidator && role != roleV4V && role != roleLightning {
			return nil, fmt.Errorf("v4v_split_role_unknown: row %d role %q is not %q, %q or %q", i, r.Role, roleValidator, roleV4V, roleLightning)
		}
		destination := strings.TrimSpace(r.Destination)
		pk := strings.ToLower(strings.TrimSpace(r.RecipientPubkey))
		if role == roleLightning {
			// A lightning row is custodial: it names the recipient's x-only
			// IDENTITY (not a usable P2PK lock key -- the 1454 receipt's
			// authorship check compares against it) and the destination the
			// seller owes the share to. Its share is never a template output
			// (splitSats excludes it).
			if destination == "" {
				return nil, fmt.Errorf("v4v_split_destination_missing: row %d is a lightning row and must carry a destination", i)
			}
			if isCompressedPub(pk) {
				return nil, fmt.Errorf("v4v_split_lightning_key_present: row %d is a lightning row and must not carry a compressed P2PK recipient key", i)
			}
			if !validLowerHex(pk, 32) {
				return nil, fmt.Errorf("v4v_split_recipient_invalid: row %d lightning recipient identity is not 64 lowercase hex (the x-only identity, no 02/03 prefix)", i)
			}
			// Uniqueness is by X-COORDINATE across every row: a lightning
			// identity is already x-only, and a payable row is compressed, so
			// strip its prefix before comparing.
			if seen[pk] {
				return nil, fmt.Errorf("v4v_split_duplicate_recipient: %s appears in more than one row (a recipient identity is globally unique across rows)", pk)
			}
			seen[pk] = true
			if seenDestination[destination] {
				return nil, fmt.Errorf("v4v_split_duplicate_destination: %s appears in more than one lightning row (destinations are unique)", destination)
			}
			seenDestination[destination] = true
		} else {
			if destination != "" {
				return nil, fmt.Errorf("v4v_split_destination_unexpected: row %d role %q must not carry a destination (only a lightning row does)", i, role)
			}
			if !isCompressedPub(pk) {
				return nil, fmt.Errorf("v4v_split_recipient_invalid: row %d recipient is not a compressed secp256k1 key", i)
			}
			// The identity is the x-coordinate, so a payable row and a lightning
			// row naming the same identity collide (02/03 is parity, not identity).
			identity := pk[2:]
			if seen[identity] {
				return nil, fmt.Errorf("v4v_split_duplicate_recipient: %s appears in more than one row (a recipient identity is globally unique across rows)", identity)
			}
			seen[identity] = true
		}
		bps, err := parseBps(r.AllocationBps)
		if err != nil {
			return nil, fmt.Errorf("v4v_split_bps_not_integer: row %d allocationBps %q is not a whole number", i, r.AllocationBps.String())
		}
		if bps < 0 || bps > v4vTotalBps || ((role == roleV4V || role == roleLightning) && bps == 0) {
			return nil, fmt.Errorf("v4v_split_bps_out_of_range: row %d allocationBps %d (validator 0..10000, v4v and lightning 1..10000)", i, bps)
		}
		total += bps
		if role == roleLightning {
			out = append(out, CommittedSplitRow{Role: role, RecipientPubkey: pk, AllocationBps: bps, Destination: destination})
			continue
		}
		out = append(out, CommittedSplitRow{Role: role, RecipientPubkey: pk, AllocationBps: bps})
	}
	if total > v4vTotalBps {
		return nil, fmt.Errorf("v4v_split_total_exceeds_10000: %d basis points allocated", total)
	}
	// Canonical order: role (validator < v4v < lightning), then recipient pubkey
	// bytes, then destination. The committed order is what the settle template
	// must reproduce, and it must be TOTAL: a lightning row has no recipient
	// pubkey, so the destination is its tie-break or two reordered lightning
	// rows would compare unequal (a cosmetic reorder would read as a change).
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := roleRank(out[i].Role), roleRank(out[j].Role); ri != rj {
			return ri < rj
		}
		if out[i].RecipientPubkey != out[j].RecipientPubkey {
			return out[i].RecipientPubkey < out[j].RecipientPubkey
		}
		return out[i].Destination < out[j].Destination
	})
	return out, nil
}

// splitOut is one payout the committed split requires for a given bid amount.
type splitOut struct {
	Recipient string
	Amount    int64
}

// v4vRowInForce reports whether a leg's status still counts toward R2's
// alreadyPaid. A `leading` or `won` leg is in force; an `outbid`, `lost` or
// `void` leg is refunded or refundable and pays nothing. This filter IS R3: a
// lead change sets the dethroned bidder's legs to `outbid` (app.go), so his
// paid total collapses to 0 exactly when his funds are refunded.
func v4vRowInForce(status string) bool { return status == "leading" || status == "won" }

// v4vAlreadyPaid is R2/R6: for each committed split recipient, the sats a
// bidder's still-in-force legs have ALREADY paid that row, read from each leg's
// committed settle template (`Bid.OutcomeTemplates.Settle.Outputs`) -- the
// numbers are a pure function of committed facts, never new state. The legs are
// walked in committed order; the caller supplies the bid store so this stays a
// pure function of (auction, bids, bidder).
func v4vAlreadyPaid(au *Auction, bids map[string]*Bid, bidder string) map[string]int64 {
	paid := map[string]int64{}
	if au == nil {
		return paid
	}
	for _, id := range au.Bids {
		b := bids[id]
		if b == nil || b.Bidder != bidder || !v4vRowInForce(b.Status) || b.OutcomeTemplates == nil {
			continue
		}
		for _, out := range b.OutcomeTemplates.Settle.Outputs {
			r, err := sigAllOutputRecipient(out.Secret)
			if err != nil {
				continue
			}
			paid[strings.ToLower(r)] += out.Amount
		}
	}
	return paid
}

// v4vRowOwed is R2: the sats THIS leg owes a row = floor(position * bps /
// 10000) - alreadyPaid, on the bidder's position AFTER this leg. It is never
// negative: a row can be paid at most its cumulative share, so the seller is
// never clawed back (R5). Rounding is always floor on the cumulative position.
func v4vRowOwed(position, bps, alreadyPaid int64) int64 {
	owed := position*bps/v4vTotalBps - alreadyPaid
	if owed < 0 {
		return 0
	}
	return owed
}

// v4vTemplateRowAmount is the total a settle template pays one recipient, over
// all the denominations its share was decomposed into. 0 means the row is
// absent from this leg's template.
func v4vTemplateRowAmount(outs []sigAllTemplateOutput, recipient string) int64 {
	var sum int64
	for _, out := range outs {
		r, err := sigAllOutputRecipient(out.Secret)
		if err != nil {
			continue
		}
		if sameKey(r, recipient) {
			sum += out.Amount
		}
	}
	return sum
}

// keysetDustFloor is the DUST FLOOR: NUT-02's input_fee_ppk is sats of input
// fee per 1000 sats, and the smallest output worth minting/spending is
// ceil(input_fee_ppk/1000) + 1. A v4v row whose owed share is below this floor
// is deferred to a later leg (R1) rather than paid at a loss. It is kept
// EXACTLY in step with the app's keysetDustFloor, and the floor is committed in
// Params (InputFeePpk) so both sides derive the same number. A fee of 0 (the
// deployed mint) gives floor 1, so "owed < floor" is "owed == 0".
func keysetDustFloor(inputFeePpk int64) int64 {
	if inputFeePpk <= 0 {
		return 1
	}
	return (inputFeePpk+999)/1000 + 1
}

// splitSats is the ROUNDING RULE, in one place (spec §6).
//
// R1/R2/R4 (dust deferral with accumulation): a non-lightning row is paid only
// what THIS leg owes it, owed = floor(position * allocationBps / 10000) -
// alreadyPaid, where position is the BIDDER's position AFTER this leg and
// alreadyPaid is what that bidder's still-in-force legs have already paid the
// row (v4vAlreadyPaid). A row whose owed share is below the mint's dust floor
// is OMITTED -- its sats stay with the seller and keep accumulating on a later
// leg -- never an error. A row that is owed is paid min(owed, delta): the
// make-up is capped at this leg's own escrow, so the seller remainder never
// goes negative, and any excess stays owed (decision 2). When the sum of the
// make-ups exceeds the escrow, rows are made up in committed order.
//
// The seller remainder is delta - sum(payments to rows): the rounding dust and
// every omitted leg, always >= 0, always paid to the seller (R5). The outputs
// therefore sum to THIS leg's escrow EXACTLY -- no sat is created or lost.
//
// Each recipient's share is then DECOMPOSED into the pinned keyset's
// denominations (a 100-sat share becomes 4 + 32 + 64), because a Cashu output
// must be a single mint denomination and a non-denomination output can never be
// signed -- it would be admitted and then strand the escrow. Rows keep their
// committed order, each row's parts ascending, and every part is paid to that
// row's recipient. A row that is legitimately owed but the pinned keyset cannot
// represent is still an error the callers refuse by name (REPRESENTABILITY, a
// separate limit from dust -- do not conflate them).
//
// A `lightning` row is EXCLUDED from the output set: it is a custodial
// obligation, never a P2PK output, so its share is not allocated here and falls
// to the seller remainder instead. The seller then holds those sats and owes
// them to the committed destination off-chain (spec §6). The same cumulative
// rule computes the amount the seller owes onward.
func splitSats(sellerWallet string, split []CommittedSplitRow, position, delta int64, alreadyPaid map[string]int64, floor int64, keys map[string]string) ([]splitOut, error) {
	seller := strings.ToLower(sellerWallet)
	if len(split) == 0 {
		return []splitOut{{Recipient: seller, Amount: delta}}, nil
	}
	out := make([]splitOut, 0, len(split)+1)
	var allocated int64
	remaining := delta
	add := func(role, recipient string, share int64) error {
		parts := splitAmount(share, keys)
		if len(parts) == 0 {
			return fmt.Errorf("the %s share of %d sats cannot be represented in the pinned keyset denominations", role, share)
		}
		for _, part := range parts {
			out = append(out, splitOut{Recipient: recipient, Amount: part})
		}
		return nil
	}
	for _, row := range split {
		// A lightning row is never a template output: skipping it here leaves its
		// share unallocated, so it lands in the seller remainder below -- the
		// custody model, not a rounding decision.
		if row.Role == roleLightning {
			continue
		}
		owed := v4vRowOwed(position, row.AllocationBps, alreadyPaid[strings.ToLower(row.RecipientPubkey)])
		if owed < floor {
			continue // R1: deferred, the sats stay with the seller
		}
		pay := owed
		if pay > remaining {
			pay = remaining // decision 2: never more than this leg's escrow
		}
		if pay <= 0 {
			continue
		}
		remaining -= pay
		allocated += pay
		if err := add(row.Role, row.RecipientPubkey, pay); err != nil {
			return nil, err
		}
	}
	if rem := delta - allocated; rem > 0 {
		if err := add("seller remainder", seller, rem); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// isSplitRecipient reports whether pubkey is one of the committed split rows.
// Used to refuse a REFUND template that pays a V4V/validator row (spec §6).
func isSplitRecipient(au *Auction, pubkey string) bool {
	for _, row := range au.V4VSplit {
		if sameKey(row.RecipientPubkey, pubkey) {
			return true
		}
	}
	return false
}

// settleMatchesSplit is the CONSENSUS check that a bid's pre-signed SETTLE
// template pays EXACTLY what this leg owes the committed split, in order: the
// rows that are owed, each decomposed into the pinned denominations (each row's
// parts ascending, rows in committed order), plus the seller remainder's parts
// when the remainder is positive.
//
// It is R1-R5, row by row. For each non-lightning row, owed = floor(position *
// bps / 10000) - alreadyPaid on the BIDDER's position AFTER this leg: a row
// whose owed share is below the dust floor MUST be ABSENT from the template (its
// sats stay with the seller), and a row that is owed MUST carry EXACTLY
// min(owed, delta) -- a pro-rata of the delta is not a make-up. Naming the row
// is what stops a bidder shorting a recipient: the chain is the only thing that
// can. It also refuses a template that adds an uncommitted output, reorders
// rows, reprices a row, names a different keyset, or cannot represent a row
// without loss (representability, a separate limit from dust).
func settleMatchesSplit(au *Auction, position, delta int64, alreadyPaid map[string]int64, floor int64, template sigAllSignedTemplate, keysetID string, keys map[string]string) error {
	// Representability first: a row that is legitimately owed but the pinned
	// keyset cannot mint is refused by name here. This is a SEPARATE limit from
	// dust (powers of two, not the fee floor) and stays an error.
	expected, err := splitSats(au.SellerWallet, au.V4VSplit, position, delta, alreadyPaid, floor, keys)
	if err != nil {
		return fmt.Errorf("sigall settle template: %w", err)
	}
	// Row-level R1/R2/R4: the omission and make-up rule, refused by name.
	// `remaining` tracks this leg's escrow exactly as splitSats does, so a
	// capped make-up is judged the same way in both places.
	remaining := delta
	for _, row := range au.V4VSplit {
		// A lightning row is never a template output: it is a custodial
		// obligation discharged off-chain, so it has no dust or make-up rule
		// here (spec §6).
		if row.Role == roleLightning {
			continue
		}
		owed := v4vRowOwed(position, row.AllocationBps, alreadyPaid[strings.ToLower(row.RecipientPubkey)])
		got := v4vTemplateRowAmount(template.Outputs, row.RecipientPubkey)
		if owed < floor {
			if got != 0 {
				return fmt.Errorf("sigall settle template pays the %s row %d sats though this bid owes it %d, below the mint's dust floor of %d: the row must be omitted and its sats stay with the seller", row.Role, got, owed, floor)
			}
			continue
		}
		want := owed
		if want > remaining {
			want = remaining
		}
		if want > 0 {
			remaining -= want
		}
		if got == want {
			continue
		}
		switch {
		case got == 0:
			return fmt.Errorf("sigall settle template omits the %s row, which this bid owes %d sats (dust floor %d)", row.Role, want, floor)
		case want == 0:
			return fmt.Errorf("sigall settle template pays the %s row %d sats, but this bid owes it none: its escrow is already committed to an earlier row", row.Role, got)
		default:
			return fmt.Errorf("sigall settle template reprices the committed split row (the %s row) to %d sats: this bid owes it %d on a %d sat position after %d already paid (a share of the %d sat delta is not a make-up)", row.Role, got, want, position, alreadyPaid[strings.ToLower(row.RecipientPubkey)], delta)
		}
	}
	switch {
	case len(template.Outputs) < len(expected):
		return errors.New("sigall settle template omits a committed v4v split output")
	case len(template.Outputs) > len(expected):
		return errors.New("sigall settle template adds an output that is not in the committed v4v split")
	}
	for i, out := range template.Outputs {
		if out.Amount <= 0 {
			return fmt.Errorf("sigall settle output %d has no positive amount", i)
		}
		if out.ID != keysetID {
			return fmt.Errorf("sigall settle output %d names keyset %q, not the pinned %q", i, out.ID, keysetID)
		}
		recipient, err := sigAllOutputRecipient(out.Secret)
		if err != nil {
			return fmt.Errorf("sigall settle output %d: %w", i, err)
		}
		if !sameKey(recipient, expected[i].Recipient) {
			return fmt.Errorf("sigall settle template output %d is not the committed split row at that index (reordered or the wrong recipient)", i)
		}
		if out.Amount != expected[i].Amount {
			return fmt.Errorf("sigall settle template output %d reprices the committed split row to %d sats (committed %d)", i, out.Amount, expected[i].Amount)
		}
	}
	return nil
}

// splitEqual reports whether two committed splits are identical row for row,
// in canonical order, including roles, recipient pubkeys and integer bps. It is
// what makes "the split is immutable" (spec §8) a testable statement rather than
// a claim.
func splitEqual(a, b []CommittedSplitRow) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// splitImmutableChanged names the immutable field a re-publish tried to change,
// or "" if the split is unchanged. It is the seam the editable-allow-list work
// will extend into the generic immutable-field check over the (seller, d)
// coordinate: an edit that changes the V4V split is refused as
// immutable_field_changed V4VSplit, because the split is part of the money
// promise (spec §8). It compares on the canonical form, so a cosmetic reorder
// is not a change.
func splitImmutableChanged(cur *Auction, next []SplitRow) string {
	nw, err := validateV4VSplit(next)
	if err != nil || !splitEqual(cur.V4VSplit, nw) {
		return "V4VSplit"
	}
	return ""
}

// sameKey compares two compressed secp256k1 keys case-insensitively.
func sameKey(a, b string) bool { return strings.EqualFold(a, b) }
