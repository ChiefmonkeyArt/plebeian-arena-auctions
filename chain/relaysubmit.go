package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Submitter turns an observed signed event into a committed chain transaction.
//
// It is deliberately an interface with one method: the observer loop has no
// business knowing whether the transaction reaches the chain through a local
// CometBFT RPC endpoint, a remote one, or a fake in a test.  That is what lets
// one observer run per validator without the loop changing.
type Submitter interface {
	SubmitEvent(ctx context.Context, event Event) (SubmitResult, error)
}

// SubmitFailure is why a submission was refused, and whether the refusal is
// worth another attempt.  An untyped error forces every caller to guess: the
// observer must retry "endpoint is closed while node is catching up" (the node
// is simply not ready) but must never retry "CheckTx rejected" (the app has
// answered, and the answer is no).
type SubmitFailure struct {
	// Transient is true when the same submission may succeed later: a
	// transport refusal, an RPC-layer error object (CometBFT reports "endpoint
	// is closed while node is catching up" there), a body that did not decode,
	// or a broadcast that returned no result.  It is false when the chain
	// itself rejected the transaction and would reject it again.
	Transient bool
	// Message is the human-readable reason, unchanged from the text this
	// package reported before it was typed.
	Message string
}

func (failure *SubmitFailure) Error() string { return failure.Message }

// appRejectionCode returns the application-level code carried in a CometBFT
// broadcast error message, or 0 when the message carries none (a transport or
// readiness refusal).
//
// CometBFT's mempool formats a CheckTx rejection as
// "tx %X is invalid: code=%d, data=%X, log='%s', codespace='%s'"
// (mempool/errors.go) and the RPC layer wraps it as
// "broadcast error on transaction validation: %w" (rpc/core/mempool.go).  A
// non-zero code is the application's ANSWER, and retrying it can never change
// it, so it must be terminal.  This is why the split is read off the MESSAGE
// and not off the RPC error object: that object carries both readiness problems
// ("endpoint is closed while node is catching up") and answers, and only the
// text tells them apart.
func appRejectionCode(message string) uint32 {
	const marker = "is invalid: code="
	start := strings.Index(message, marker)
	if start < 0 {
		return 0
	}
	digits := message[start+len(marker):]
	end := 0
	for end < len(digits) && digits[end] >= '0' && digits[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	code, err := strconv.ParseUint(digits[:end], 10, 32)
	if err != nil {
		return 0
	}
	return uint32(code)
}

// IsTransientSubmit reports whether err carries a *SubmitFailure that says the
// same submission may be attempted again.  It walks the whole wrap chain, so a
// caller may wrap the failure with context (as the observer does) without
// hiding the classification.
func IsTransientSubmit(err error) bool {
	for err != nil {
		if failure, ok := err.(*SubmitFailure); ok && failure.Transient {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

// IsAppRejection reports whether err carries a *SubmitFailure whose message is
// the application's own rejection (a CheckTx code in the CometBFT broadcast
// error).  Like IsTransientSubmit it walks the whole wrap chain.
//
// Such a refusal is deterministic for the committed state the node had when it
// answered, but that state moves: a bid or supersession that arrives before its
// create's block has committed is rejected with "unknown auction" or "update
// must reference the auction root" and succeeds one block later.  So it is
// worth retrying -- but only a bounded number of times, unlike a transport
// refusal, which says nothing about the transaction and is retried without
// limit.
func IsAppRejection(err error) bool {
	for err != nil {
		if failure, ok := err.(*SubmitFailure); ok && appRejectionCode(failure.Message) != 0 {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

// SubmitResult mirrors what the HTTP /api/tx path already reports back: the
// height the transaction landed at and the application code.  A caller can log
// it and a test can assert on it.
type SubmitResult struct {
	Height int64
	Code   uint32
	TxHash string
}

// EventTransaction builds the exact transaction bytes the gateway's /api/tx
// path submits: the compact JSON of the Nostr event, which is what decodeTx
// unmarshals.  Both transports must agree byte for byte, so there is one
// function and not two.
func EventTransaction(event Event) ([]byte, error) {
	raw, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, err
	}
	// Prove the shape now rather than at submit time: a round-trip through the
	// app's own decoder catches a malformed event here, not three hops later.
	if _, err := decodeTx(compact.Bytes()); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

// RPCSubmitter submits events through CometBFT RPC endpoints'
// broadcast_tx_sync.  It speaks plain HTTP/JSON so the ingest links no extra
// client, and it fans out to every validator's RPC.
//
// Fan-out is the point (handover §3, workstream C): blocks are produced on
// demand, and CometBFT's handleTxsAvailable fires on the LOCAL TxsAvailable
// channel, so a tx sitting in a non-proposer's mempool waits for that
// validator's turn — up to CreateEmptyBlocksInterval.  Submitting to every
// validator's RPC guarantees the current proposer has the tx in its own
// mempool, and then the block lands within TimeoutCommit (300 ms) plus one
// round: <= 2 s, which is the bound a client may rely on.
type RPCSubmitter struct {
	// RPCURL is a single validator RPC base, e.g. http://127.0.0.1:26657.  It is
	// kept for callers that deliberately submit to one node; URLs, when set,
	// takes precedence.
	RPCURL string
	// URLs are the validator RPC bases to fan out to.  Success is "at least one
	// node INSERTED the tx into its mempool (CheckTx code 0)", or a cache hit
	// the node's /check_tx confirms the application admits; the rest only
	// matter when none accepted.
	URLs []string
	// Timeout bounds one endpoint's submission.  Zero means 20s.
	Timeout time.Duration
	// Client overrides the HTTP client; nil uses one with Timeout.
	Client *http.Client
}

// endpoints is the deduplicated fan-out list, with RPCURL as the fallback.
func (submitter RPCSubmitter) endpoints() []string {
	seen := map[string]struct{}{}
	var endpoints []string
	for _, url := range append(append([]string(nil), submitter.URLs...), submitter.RPCURL) {
		if url == "" {
			continue
		}
		if _, duplicate := seen[url]; duplicate {
			continue
		}
		seen[url] = struct{}{}
		endpoints = append(endpoints, url)
	}
	return endpoints
}

func (submitter RPCSubmitter) SubmitEvent(ctx context.Context, event Event) (SubmitResult, error) {
	endpoints := submitter.endpoints()
	if len(endpoints) == 0 {
		return SubmitResult{}, &SubmitFailure{Message: "submitter requires an RPC URL"}
	}
	tx, err := EventTransaction(event)
	if err != nil {
		// A malformed event can never commit; retrying it is pointless.
		return SubmitResult{}, &SubmitFailure{Message: err.Error()}
	}

	var (
		accepted  SubmitResult
		anyOK     bool
		firstErr  error
		anyOpen   bool
		anyFailed bool
	)
	for _, endpoint := range endpoints {
		result, err := submitter.submitOne(ctx, endpoint, tx)
		if err == nil {
			if !anyOK {
				accepted, anyOK = result, true
			}
			continue
		}
		anyFailed = true
		if firstErr == nil {
			firstErr = err
		}
		if IsTransientSubmit(err) {
			anyOpen = true
		}
	}
	if anyOK {
		// One endpoint accepting is enough: the tx is in a mempool and will be
		// proposed when that validator's turn comes.
		return accepted, nil
	}
	if !anyFailed {
		return SubmitResult{}, &SubmitFailure{Transient: true, Message: "no validator accepted the transaction"}
	}
	if anyOpen {
		// At least one refusal was transient, so the same submission may still
		// succeed later; report it as transient regardless of the first error.
		return SubmitResult{}, &SubmitFailure{Transient: true, Message: firstErr.Error()}
	}
	return SubmitResult{}, firstErr
}

// submitOne submits tx to a single endpoint.  It classifies the outcome: an
// accepted tx (CheckTx code 0) is success (nil); a cache hit ("tx already
// exists in cache") is RESOLVED by asking the same node's /check_tx for the
// application's verdict -- code 0 is success, a non-zero code is terminal with
// the app's reason, and an unreachable /check_tx is transient; a CometBFT
// RPC-layer error object, a transport error, an undecodable body, or a missing
// result is transient; and an application-level CheckTx rejection is terminal.
func (submitter RPCSubmitter) submitOne(ctx context.Context, endpoint string, tx []byte) (SubmitResult, error) {
	timeout := submitter.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	url := fmt.Sprintf("%s/broadcast_tx_sync?tx=0x%s", endpoint, hex.EncodeToString(tx))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return SubmitResult{}, &SubmitFailure{Message: err.Error()}
	}
	client := submitter.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	response, err := client.Do(request)
	if err != nil {
		return SubmitResult{}, &SubmitFailure{Transient: true, Message: err.Error()}
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))

	var decoded struct {
		Result *struct {
			Code uint32 `json:"code"`
			Log  string `json:"log"`
			Hash string `json:"hash"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
			Data    string `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return SubmitResult{}, &SubmitFailure{Transient: true, Message: fmt.Sprintf("decode broadcast result: %v", err)}
	}
	if decoded.Error != nil {
		message := decoded.Error.Data
		if message == "" {
			message = decoded.Error.Message
		}
		// "tx already exists in cache" is not an answer, and waiting cannot make
		// it one: CometBFT returns ErrTxInCache from checkTxAsync's cache probe
		// BEFORE CheckTx runs, and its Update() KEEPS a successfully committed
		// tx in the cache (only a FAILING result is removed), so a retry keeps
		// hitting the cache forever.  Ask the node's /check_tx, which calls the
		// app's CheckTx directly and never consults the mempool cache, for the
		// APPLICATION's verdict.
		if strings.Contains(message, "already exists in cache") {
			code, log, err := submitter.checkTxVerdict(ctx, endpoint, tx)
			if err != nil {
				// The node cannot give the app's verdict: retryable, like any
				// other readiness problem.
				return SubmitResult{}, &SubmitFailure{Transient: true, Message: fmt.Sprintf("cache hit; check_tx unavailable: %v", err)}
			}
			if code != 0 {
				// The application's answer, and it is terminal: a bid already
				// recorded (or the lot already closed), a create whose shape is
				// refused.  The event is settled, not retried.
				return SubmitResult{}, &SubmitFailure{Message: fmt.Sprintf("CheckTx rejected: %s", log)}
			}
			// The app admits it: already committed, or in a mempool.  Either way
			// it is settled -- a cache hit is never re-inserted.
			return SubmitResult{Code: 0, TxHash: txHash(tx)}, nil
		}
		// The error object carries both the application's rejections and
		// readiness problems, so read the split off the message: a CheckTx
		// code is an answer (terminal), anything else (e.g. "endpoint is closed
		// while node is catching up") is transient.
		if appRejectionCode(message) != 0 {
			return SubmitResult{}, &SubmitFailure{Message: fmt.Sprintf("broadcast rejected: %s", message)}
		}
		return SubmitResult{}, &SubmitFailure{Transient: true, Message: fmt.Sprintf("broadcast rejected: %s", message)}
	}
	if decoded.Result == nil {
		return SubmitResult{}, &SubmitFailure{Transient: true, Message: "broadcast returned no result"}
	}
	if decoded.Result.Code != 0 {
		// The application answered: the chain will not accept this tx later.
		return SubmitResult{}, &SubmitFailure{Message: fmt.Sprintf("CheckTx rejected: %s", decoded.Result.Log)}
	}
	return SubmitResult{Code: decoded.Result.Code, TxHash: decoded.Result.Hash}, nil
}

// checkTxVerdict asks one node's /check_tx RPC for the APPLICATION's verdict on
// tx, and returns the app's code and log.  It exists for the cache-hit case:
// CometBFT's /check_tx handler calls ProxyAppMempool.CheckTx directly
// (rpc/core/mempool.go CheckTx) and never consults the CListMempool cache, so it
// answers for a transaction the mempool already holds -- including a committed
// one, which the cache keeps forever (clist_mempool.Update re-adds a successful
// tx and only removes a failing one).
//
// A non-zero HTTP/RPC error is returned as an error (a readiness or transport
// problem, which the caller treats as transient); the app's own non-zero code is
// NOT an error, it is the answer, and comes back as code+log.
func (submitter RPCSubmitter) checkTxVerdict(ctx context.Context, endpoint string, tx []byte) (uint32, string, error) {
	timeout := submitter.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	url := fmt.Sprintf("%s/check_tx?tx=0x%s", endpoint, hex.EncodeToString(tx))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	client := submitter.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))

	var decoded struct {
		Result *struct {
			Code uint32 `json:"code"`
			Log  string `json:"log"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
			Data    string `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return 0, "", fmt.Errorf("decode check_tx result: %w", err)
	}
	if decoded.Error != nil {
		message := decoded.Error.Data
		if message == "" {
			message = decoded.Error.Message
		}
		return 0, "", errors.New("check_tx: " + message)
	}
	if decoded.Result == nil {
		return 0, "", errors.New("check_tx returned no result")
	}
	return decoded.Result.Code, decoded.Result.Log, nil
}

// MemorySubmitter records submissions in memory.  It exists so the observer loop
// and its reconnect behaviour can be tested without a chain, and so a validator
// process that only wants to observe can be started without a broadcaster.
type MemorySubmitter struct {
	mu          sync.Mutex
	submissions []Event
	failures    map[string]error
	remaining   map[string]int
	always      map[string]error
	attempts    map[string]int
}

func NewMemorySubmitter() *MemorySubmitter {
	return &MemorySubmitter{
		failures:  map[string]error{},
		remaining: map[string]int{},
		always:    map[string]error{},
		attempts:  map[string]int{},
	}
}

// FailEvery makes the submitter return err for the named event, once.  A later
// attempt at the same event succeeds, so it exercises "retry once and commit".
func (submitter *MemorySubmitter) FailEvery(eventID string, err error) {
	submitter.FailTimes(eventID, err, 1)
}

// FailTimes makes the submitter return err for the next n attempts at the named
// event, then succeed.  It models a refusal the next block fixes (a bid that
// arrived before its create's block committed).
func (submitter *MemorySubmitter) FailTimes(eventID string, err error, times int) {
	submitter.mu.Lock()
	defer submitter.mu.Unlock()
	submitter.failures[eventID] = err
	submitter.remaining[eventID] = times
}

// FailAlways makes the submitter return err for the named event on every
// attempt, until ClearFailures removes it.  It exercises a retry that has to
// back off and try again several times before it can commit.
func (submitter *MemorySubmitter) FailAlways(eventID string, err error) {
	submitter.mu.Lock()
	defer submitter.mu.Unlock()
	submitter.always[eventID] = err
}

// ClearFailures drops every one-shot and persistent failure for the named event.
func (submitter *MemorySubmitter) ClearFailures(eventID string) {
	submitter.mu.Lock()
	defer submitter.mu.Unlock()
	delete(submitter.failures, eventID)
	delete(submitter.remaining, eventID)
	delete(submitter.always, eventID)
}

// Attempts is how many times SubmitEvent was called for the named event,
// successful or not; a test uses it to prove a retry actually happened.
func (submitter *MemorySubmitter) Attempts(eventID string) int {
	submitter.mu.Lock()
	defer submitter.mu.Unlock()
	return submitter.attempts[eventID]
}

func (submitter *MemorySubmitter) SubmitEvent(_ context.Context, event Event) (SubmitResult, error) {
	submitter.mu.Lock()
	defer submitter.mu.Unlock()
	submitter.attempts[event.ID]++
	if err, ok := submitter.always[event.ID]; ok {
		return SubmitResult{}, err
	}
	if remaining := submitter.remaining[event.ID]; remaining > 0 {
		submitter.remaining[event.ID] = remaining - 1
		return SubmitResult{}, submitter.failures[event.ID]
	}
	submitter.submissions = append(submitter.submissions, event)
	return SubmitResult{Height: int64(len(submitter.submissions)), TxHash: event.ID}, nil
}

// Submissions returns the events accepted so far, oldest first.  The slice is a
// copy, so a test cannot accidentally mutate the record.
func (submitter *MemorySubmitter) Submissions() []Event {
	submitter.mu.Lock()
	defer submitter.mu.Unlock()
	out := make([]Event, len(submitter.submissions))
	copy(out, submitter.submissions)
	return out
}
