package main

// Validator-run settlement (ADR 0009 restored, Reckless ADR-0072): an outbid
// leg is refunded by the validators themselves, while the lot is still open,
// with no facilitator and no bidder browser.

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeArenaMint is a minimal NUT-03/07/09 mint over testMint: it signs the
// swap's outputs, remembers spent inputs, and restores what it signed.
type fakeArenaMint struct {
	t        *testing.T
	m        *testMint
	mu       sync.Mutex
	spent    map[string]bool
	signed   map[string]blindSig
	swaps    int
	witness  string
	refuseAs int // when non-zero, every swap answers this status
}

func newFakeArenaMint(t *testing.T, m *testMint) (*fakeArenaMint, *httptest.Server) {
	f := &fakeArenaMint{t: t, m: m, spent: map[string]bool{}, signed: map[string]blindSig{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeArenaMint) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/swap":
		var req struct {
			Inputs []struct {
				Secret  string `json:"secret"`
				Witness string `json:"witness"`
			} `json:"inputs"`
			Outputs []SignOutput `json:"outputs"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		f.swaps++
		if f.refuseAs != 0 {
			w.WriteHeader(f.refuseAs)
			w.Write([]byte(`{"detail":"refused"}`))
			return
		}
		for _, in := range req.Inputs {
			if f.spent[in.Secret] {
				w.WriteHeader(400)
				w.Write([]byte(`{"detail":"Token already spent."}`))
				return
			}
		}
		if len(req.Inputs) > 0 {
			f.witness = req.Inputs[0].Witness
		}
		var sigs []blindSig
		for _, o := range req.Outputs {
			bs := f.m.blindSign(f.t, o)
			f.signed[o.B] = bs
			sigs = append(sigs, bs)
		}
		for _, in := range req.Inputs {
			f.spent[in.Secret] = true
		}
		json.NewEncoder(w).Encode(map[string]any{"signatures": sigs})
	case "/v1/checkstate":
		var req struct {
			Ys []string `json:"Ys"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		// The fake tracks secrets, not Ys: anything spent means every input is.
		state := "UNSPENT"
		if len(f.spent) > 0 {
			state = "SPENT"
		}
		var states []map[string]string
		for range req.Ys {
			states = append(states, map[string]string{"state": state})
		}
		json.NewEncoder(w).Encode(map[string]any{"states": states})
	case "/v1/restore":
		var req struct {
			Outputs []SignOutput `json:"outputs"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		var outs []SignOutput
		var sigs []blindSig
		for _, o := range req.Outputs {
			if bs, ok := f.signed[o.B]; ok {
				outs = append(outs, o)
				sigs = append(sigs, bs)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"outputs": outs, "signatures": sigs})
	default:
		http.NotFound(w, r)
	}
}

// fakeValidatorRPC captures broadcast_tx_sync payloads.
func fakeValidatorRPC(t *testing.T) (*httptest.Server, *[][]byte) {
	var txs [][]byte
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := strings.TrimPrefix(r.URL.Query().Get("tx"), "0x")
		b, err := hex.DecodeString(raw)
		if err != nil {
			t.Errorf("bad tx hex: %v", err)
		}
		mu.Lock()
		txs = append(txs, b)
		mu.Unlock()
		w.Write([]byte(`{"result":{"code":0,"log":""}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &txs
}

func committeeSigFor(t *testing.T, a *App, bid *Bid) string {
	t.Helper()
	_, outs, err := a.st.settlementOutputs(bid, "refund")
	if err != nil {
		t.Fatal(err)
	}
	return groupSign(t, sigAllMessage(bid.Proofs, outs))
}

// TestValidatorRefundsAnOutbidLegWhileTheLotIsOpen is the launch gate in
// miniature: the validator swaps the outbid escrow at the mint and records the
// refund, and the chain accepts it while the auction is still open.
func TestValidatorRefundsAnOutbidLegWhileTheLotIsOpen(t *testing.T) {
	a, m, id, ev1 := dueRefundApp(t)
	mint, mintSrv := newFakeArenaMint(t, m)
	rpc, txs := fakeValidatorRPC(t)
	a.st.Params.MintURL = mintSrv.URL
	bid := a.st.Bids[ev1.ID]
	sig := committeeSigFor(t, a, bid)
	tmpl, _ := sigAllTemplateNamed(bid.OutcomeTemplates, "refund")

	if err := newMintExecutor(rpc.URL).Execute(a.st, bid, "refund", sig); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if mint.swaps != 1 {
		t.Fatalf("mint swaps = %d, want 1", mint.swaps)
	}
	var wit struct {
		Signatures []string `json:"signatures"`
	}
	if json.Unmarshal([]byte(mint.witness), &wit) != nil || len(wit.Signatures) != 2 ||
		wit.Signatures[0] != tmpl.BidderSignature || wit.Signatures[1] != sig {
		t.Fatalf("witness must carry the bidder's then the committee's signature, got %s", mint.witness)
	}
	if len(*txs) != 1 {
		t.Fatalf("settle txs submitted = %d, want 1", len(*txs))
	}
	finalize(t, a, 12, tNow+2, (*txs)[0])
	if got := a.st.Bids[ev1.ID].Settled; got != "refund" {
		t.Fatalf("bid settled = %q, want refund", got)
	}
	if st := findAuctionStatus(a, id); st != "open" {
		t.Fatalf("lot status = %q: the refund must land while the lot is still open", st)
	}
}

// TestValidatorRecordsARefundSomeoneElseAlreadySwapped: the escrow was already
// swapped (another validator, the bidder's app, a facilitator): the mint's
// restore gives back the committed outputs and the move is still recorded.
func TestValidatorRecordsARefundSomeoneElseAlreadySwapped(t *testing.T) {
	a, m, _, ev1 := dueRefundApp(t)
	_, mintSrv := newFakeArenaMint(t, m)
	rpc, txs := fakeValidatorRPC(t)
	a.st.Params.MintURL = mintSrv.URL
	bid := a.st.Bids[ev1.ID]
	sig := committeeSigFor(t, a, bid)
	x := newMintExecutor(rpc.URL)
	if err := x.Execute(a.st, bid, "refund", sig); err != nil {
		t.Fatal(err)
	}
	// Second executor: swap refused as spent, restore recovers the same proofs.
	if err := x.Execute(a.st, bid, "refund", sig); err != nil {
		t.Fatalf("second executor must recover through restore: %v", err)
	}
	if len(*txs) != 2 || string((*txs)[0]) != string((*txs)[1]) {
		t.Fatal("both executors must submit the identical settle tx")
	}
	finalize(t, a, 12, tNow+2, (*txs)[0])
	if a.st.Bids[ev1.ID].Settled != "refund" {
		t.Fatal("refund not recorded")
	}
}

// TestARefusedSwapIsNotRecorded: a mint that refuses moves nothing and nothing
// is recorded; the pass retries later.
func TestARefusedSwapIsNotRecorded(t *testing.T) {
	a, m, _, ev1 := dueRefundApp(t)
	mint, mintSrv := newFakeArenaMint(t, m)
	mint.refuseAs = 500
	rpc, txs := fakeValidatorRPC(t)
	a.st.Params.MintURL = mintSrv.URL
	bid := a.st.Bids[ev1.ID]
	if err := newMintExecutor(rpc.URL).Execute(a.st, bid, "refund", committeeSigFor(t, a, bid)); err == nil {
		t.Fatal("a refused swap must be an error")
	}
	if len(*txs) != 0 {
		t.Fatal("a refused swap must not submit a settle tx")
	}
}

type recordingExecutor struct{ calls []string }

func (r *recordingExecutor) Execute(st *State, bid *Bid, outcome, sig string) error {
	r.calls = append(r.calls, bid.ID+"|"+outcome)
	return nil
}

// TestTheFirstRankedValidatorExecutesAtOnceAndOthersFailOver: rank 0 signs and
// executes on the first tick; rank 1 waits settlementFailoverSec first.
func TestTheFirstRankedValidatorExecutesAtOnceAndOthersFailOver(t *testing.T) {
	a, _, _, ev1 := dueRefundApp(t)
	rec := &recordingRelay{}
	pub := newTestPublisher(t, a, rec, StateCommitEvery, 0, func() int64 { return tNow + 2 })
	k0, k1 := newBidder(t).pub, newBidder(t).pub
	if strings.ToLower(k1) < strings.ToLower(k0) {
		k0, k1 = k1, k0
	}
	validators := []ValidatorKey{{Pubkey: k1}, {Pubkey: k0}}
	bid := a.st.Bids[ev1.ID]
	signer := &fakeCommitteeSigner{code: 200, res: releaseResult{Signature: committeeSigFor(t, a, bid)}}

	first := newSignerState()
	ex0 := &recordingExecutor{}
	first.exec = ex0
	settlementTick(a, pub, signer, validators, k0, first)
	if len(ex0.calls) != 1 || ex0.calls[0] != ev1.ID+"|refund" {
		t.Fatalf("rank 0 must execute the refund on its first tick, calls = %v", ex0.calls)
	}

	second := newSignerState()
	ex1 := &recordingExecutor{}
	second.exec = ex1
	settlementTick(a, pub, signer, validators, k1, second)
	if len(ex1.calls) != 0 {
		t.Fatal("rank 1 must wait before failing over")
	}
	// Pretend the move has been due for longer than one failover step.
	second.firstDue[ev1.ID+"|refund"] -= settlementFailoverSec
	settlementTick(a, pub, signer, validators, k1, second)
	if len(ex1.calls) != 1 {
		t.Fatalf("rank 1 must fail over after %ds, calls = %v", settlementFailoverSec, ex1.calls)
	}
	if got := settlementRank(validators, "not-a-validator"); got != -1 {
		t.Fatalf("a non-validator rank = %d, want -1", got)
	}
}

func findAuctionStatus(a *App, id string) string {
	if au := a.st.Auctions[id]; au != nil {
		return au.Status
	}
	for _, au := range a.st.Auctions {
		if au.RootID == id {
			return au.Status
		}
	}
	return ""
}
