package main

// Validator-run settlement (ADR 0009 restored; Reckless ADR-0070).
//
// The validators move escrows themselves again, the moment a block makes a
// move due -- above all the REFUND of an outbid leg, so a bidder's sats are
// back in their wallet within seconds, while the lot is still open, with no
// click and no browser open. This is what v0.5.0 push settlement did; the
// 2026-11-24 settlement-facilitator increment moved the mint swap out to a
// separate always-on service, and when that service was not running nobody
// was refunded until the bidder's own tab happened to be open.
//
// The validator is an EXECUTOR, not an author, exactly as the facilitator is:
// it builds no outputs and chooses no destination. The outputs are the
// bidder's own pre-signed outcome template, committed on chain; the swap is
// the 2-of-2 SIG_ALL spend (the bidder's pre-signature plus the committee's
// FROST signature over the same committed digest); the mint only accepts that
// exact transaction; and the settle tx it records is checked by every
// validator in verifySettle. The worst a broken executor can do is delay.
//
// Failover: every validator runs the pass. Ranked by pubkey, validator k acts
// on a move only once it has been due for k*settlementFailoverSec, so the
// first-ranked validator does the work and any one of the others takes over
// within seconds if it is down. A second executor (another validator, a
// facilitator, or the bidder's own app) is harmless: the mint refuses a second
// swap of the same proofs, the restore endpoint (NUT-09) returns the same blind
// signatures for the committed outputs, and the chain records a move once.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// settlementFailoverSec is how long each lower-ranked validator waits, per
// rank, before acting on a due move nobody has recorded yet.
const settlementFailoverSec = 5

// settlementRecheckSec is how long an executor waits for its own settle tx to
// land before it tries the move again (idempotent: spent -> restore -> resubmit).
const settlementRecheckSec = 15

// settlementExecutor carries out one due move whose committee signature this
// validator holds. Kept an interface so the pass is testable without a mint.
type settlementExecutor interface {
	Execute(st *State, bid *Bid, outcome, committeeSig string) error
}

// settlementRank is this validator's 0-based position among Params.Validators
// sorted by lowercase pubkey, or -1 when it is not a validator.
func settlementRank(validators []ValidatorKey, myPubkey string) int {
	keys := make([]string, 0, len(validators))
	for _, v := range validators {
		keys = append(keys, strings.ToLower(v.Pubkey))
	}
	sort.Strings(keys)
	me := strings.ToLower(myPubkey)
	for i, k := range keys {
		if k == me {
			return i
		}
	}
	return -1
}

// mintExecutor is the production executor: it swaps at the committed mint and
// records the result through this validator's own loopback CometBFT RPC.
type mintExecutor struct {
	rpc string
	hc  *http.Client
}

func newMintExecutor(rpc string) *mintExecutor {
	return &mintExecutor{rpc: strings.TrimRight(rpc, "/"), hc: &http.Client{Timeout: 10 * time.Second}}
}

// mintBlindSig is one output of the mint's swap or restore answer.
type mintBlindSig struct {
	ID     string `json:"id"`
	Amount int64  `json:"amount"`
	C_     string `json:"C_"`
	DLEQ   *struct {
		E string `json:"e"`
		S string `json:"s"`
	} `json:"dleq"`
}

// mintSwapError is a swap the mint answered but refused.
type mintSwapError struct {
	Mint   string
	Status int
	Body   string
}

func (e *mintSwapError) Error() string {
	body := strings.TrimSpace(e.Body)
	if body == "" {
		body = "(empty body)"
	}
	if len(body) > 300 {
		body = body[:300]
	}
	return fmt.Sprintf("mint swap at %s refused: HTTP %d: %s", e.Mint, e.Status, body)
}

func (x *mintExecutor) Execute(st *State, bid *Bid, outcome, committeeSig string) error {
	template, outs, err := st.settlementOutputs(bid, outcome)
	if err != nil {
		return err
	}
	mint := strings.TrimRight(st.Params.MintURL, "/")
	if mint == "" {
		return errors.New("no committed mint")
	}
	sigs, swapErr := x.swap(mint, bid.Proofs, outs, template.BidderSignature, committeeSig)
	if swapErr != nil {
		// Someone (this validator before a restart, another validator, the
		// facilitator, the bidder's app) may already have swapped the escrow.
		// The committed outputs are deterministic, so the mint's restore gives
		// back the same blind signatures and the move can still be recorded.
		spent, err := x.spent(mint, bid.Proofs)
		if err != nil || !spent {
			return swapErr
		}
		sigs, err = x.restore(mint, outs)
		if err != nil {
			return fmt.Errorf("escrow already spent; restore of the committed outputs failed: %w", err)
		}
	}
	proofs, err := unblindCommittedOutputs(st.Params, template, outs, sigs)
	if err != nil {
		return err
	}
	return x.submit(makeSettle(&settleTx{Bid: bid.ID, Outcome: outcome, Proofs: proofs, Sig: committeeSig}))
}

func (x *mintExecutor) post(url string, body any, out any) (int, []byte, error) {
	b, _ := json.Marshal(body)
	resp, err := x.hc.Post(url, "application/json", bytes.NewReader(b)) // #nosec G107 -- the committed mint URL
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if out != nil && resp.StatusCode == 200 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, raw, err
		}
	}
	return resp.StatusCode, raw, nil
}

// swap spends the escrow's committed proofs into the committed template's
// outputs. The witness sits on inputs[0] only and carries BOTH signatures,
// bidder then committee (contract §4).
func (x *mintExecutor) swap(mint string, inputs []Proof, outs []SignOutput, bidderSig, committeeSig string) ([]mintBlindSig, error) {
	type in struct {
		ID      string `json:"id"`
		Amount  int64  `json:"amount"`
		Secret  string `json:"secret"`
		C       string `json:"C"`
		Witness string `json:"witness,omitempty"`
	}
	w, _ := json.Marshal(map[string][]string{"signatures": {bidderSig, committeeSig}})
	ins := make([]in, len(inputs))
	for i, p := range inputs {
		ins[i] = in{ID: p.ID, Amount: p.Amount, Secret: p.Secret, C: p.C}
		if i == 0 {
			ins[i].Witness = string(w)
		}
	}
	var r struct {
		Signatures []mintBlindSig `json:"signatures"`
	}
	code, raw, err := x.post(mint+"/v1/swap", map[string]any{"inputs": ins, "outputs": outs}, &r)
	if err != nil && code == 0 {
		return nil, fmt.Errorf("mint unreachable at %s: %w", mint, err)
	}
	if code != 200 {
		return nil, &mintSwapError{Mint: mint, Status: code, Body: string(raw)}
	}
	if err != nil {
		return nil, fmt.Errorf("mint swap at %s: unreadable answer: %w", mint, err)
	}
	if len(r.Signatures) != len(outs) {
		return nil, fmt.Errorf("mint swap at %s: %d signatures for %d outputs", mint, len(r.Signatures), len(outs))
	}
	return r.Signatures, nil
}

// spent asks the mint (NUT-07) whether any escrow proof is already spent.
func (x *mintExecutor) spent(mint string, proofs []Proof) (bool, error) {
	ys := make([]string, 0, len(proofs))
	for _, p := range proofs {
		y, err := proofY(p.Secret)
		if err != nil {
			return false, err
		}
		ys = append(ys, y)
	}
	var r struct {
		States []struct {
			State string `json:"state"`
		} `json:"states"`
	}
	code, _, err := x.post(mint+"/v1/checkstate", map[string]any{"Ys": ys}, &r)
	if err != nil || code != 200 {
		return false, fmt.Errorf("checkstate at %s failed (HTTP %d)", mint, code)
	}
	for _, s := range r.States {
		if s.State == "SPENT" {
			return true, nil
		}
	}
	return false, nil
}

// restore (NUT-09) returns the mint's blind signatures for outputs it already
// signed: the committed template's outputs, whoever swapped them.
func (x *mintExecutor) restore(mint string, outs []SignOutput) ([]mintBlindSig, error) {
	var r struct {
		Outputs    []SignOutput   `json:"outputs"`
		Signatures []mintBlindSig `json:"signatures"`
	}
	code, _, err := x.post(mint+"/v1/restore", map[string]any{"outputs": outs}, &r)
	if err != nil || code != 200 {
		return nil, fmt.Errorf("restore at %s failed (HTTP %d)", mint, code)
	}
	if len(r.Signatures) != len(outs) || len(r.Outputs) != len(outs) {
		return nil, fmt.Errorf("restore at %s returned %d of %d outputs", mint, len(r.Signatures), len(outs))
	}
	byB := make(map[string]mintBlindSig, len(r.Outputs))
	for i, o := range r.Outputs {
		byB[o.B] = r.Signatures[i]
	}
	ordered := make([]mintBlindSig, len(outs))
	for i, o := range outs {
		s, ok := byB[o.B]
		if !ok {
			return nil, fmt.Errorf("restore at %s is missing committed output %d", mint, i)
		}
		ordered[i] = s
	}
	return ordered, nil
}

// unblindCommittedOutputs turns the mint's answer into proofs: C = C_ - r*A
// with the committed template's own r, each checked by its NUT-12 DLEQ. The
// chain re-checks all of this in verifySettle.
func unblindCommittedOutputs(p Params, template sigAllSignedTemplate, outs []SignOutput, sigs []mintBlindSig) ([]Proof, error) {
	if len(sigs) != len(outs) || len(template.Outputs) != len(outs) {
		return nil, errors.New("mint answer does not match the committed outputs")
	}
	proofs := make([]Proof, len(sigs))
	for i, bs := range sigs {
		o := outs[i]
		if bs.Amount != o.Amount || bs.ID != o.ID || bs.DLEQ == nil {
			return nil, errors.New("mint answer does not match the committed outputs")
		}
		A, err := parsePub(p.Keys[strconv.FormatInt(o.Amount, 10)])
		if err != nil {
			return nil, fmt.Errorf("keyset key for %d: %w", o.Amount, err)
		}
		Cb, err := parsePub(bs.C_)
		if err != nil {
			return nil, err
		}
		r, err := parseScalar(template.Outputs[i].R)
		if err != nil {
			return nil, err
		}
		C := add(Cb, neg(mul(r, A)))
		pr := Proof{ID: o.ID, Amount: o.Amount, Secret: template.Outputs[i].Secret, C: hex.EncodeToString(C.SerializeCompressed()),
			DLEQ: &DLEQ{E: bs.DLEQ.E, S: bs.DLEQ.S, R: template.Outputs[i].R}}
		if err := verifyDLEQ(pr, A); err != nil {
			return nil, fmt.Errorf("mint DLEQ: %w", err)
		}
		proofs[i] = pr
	}
	return proofs, nil
}

// submit records the move on chain through this validator's own RPC. A tx the
// mempool already holds, or a move already recorded, is success.
func (x *mintExecutor) submit(tx []byte) error {
	resp, err := x.hc.Get(fmt.Sprintf("%s/broadcast_tx_sync?tx=0x%s", x.rpc, hex.EncodeToString(tx))) // #nosec G107 -- own loopback RPC, hex payload
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var rr struct {
		Result struct {
			Code uint32 `json:"code"`
			Log  string `json:"log"`
		} `json:"result"`
		Error *struct {
			Data string `json:"data"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rr); err != nil {
		return fmt.Errorf("settle tx: unreadable RPC answer: %w", err)
	}
	if rr.Error != nil && !strings.Contains(rr.Error.Data, "already exists") {
		return fmt.Errorf("settle tx: %s", rr.Error.Data)
	}
	if rr.Result.Code != 0 && !strings.Contains(rr.Result.Log, "already settled") {
		return fmt.Errorf("settle tx refused: %s", rr.Result.Log)
	}
	return nil
}
