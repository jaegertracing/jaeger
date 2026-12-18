// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const defaultTTL = 60 * time.Second

// forfeitTimeout bounds the Forfeit read and delete. Close calls Forfeit during
// shutdown, so an unresponsive cluster must not hold shutdown open longer than
// the default request timeout would normally allow.
const forfeitTimeout = 10 * time.Second

var errLockOwnership = errors.New("this host does not own the resource lock")

// Requester is the part of the Elasticsearch client the lock needs: it sends a
// fully-formed request and hands back the raw response. The lock arbitrates
// between hosts with Elasticsearch's own concurrency control, so it has to read
// the status code (201 created, 409 version conflict) instead of the client's
// 200-only convenience path.
type Requester interface {
	Perform(*http.Request) (*http.Response, error)
}

// Lock is a distributed lock backed by one document per resource in an
// Elasticsearch index.
//
// A lease is a document whose ID is the resource name, holding the owner and the
// time the lease expires. Elasticsearch has no per-document TTL, so the expiry is
// part of the document and an expired lease is treated as unowned.
//
// Acquisition uses op_type=create, which fails with 409 while the document
// exists, so exactly one host can create the lease. Extending or taking over an
// expired lease is a conditional write (if_seq_no + if_primary_term) against the
// version read moments earlier, so a second host racing for the same expiry
// loses with 409 instead of overwriting the winner.
//
// Expiry is written with the holder's clock and compared with the clock of any
// host that checks or takes over the lease, so hosts sharing the index must have
// synchronized clocks. A host whose clock is ahead by a full lease lifetime can
// treat an active lease as expired.
type Lock struct {
	client Requester
	// index is the index holding the lease documents. It relies on Elasticsearch's
	// auto-create on the first acquisition, so the cluster has to allow that for
	// the lease index; a cluster with auto-create disabled returns an error from
	// the first Acquire rather than a lock.
	index string
	// owner identifies this process in every lease it writes.
	owner string
	// queryTimeout bounds each request when it is shorter than the lease
	// deadline, matching the Elasticsearch client's own query_timeout. Zero
	// means only the lease deadline applies.
	queryTimeout time.Duration
	// now is a field so tests can move the clock instead of sleeping.
	now func() time.Time
}

// lease is the document body stored per resource.
type lease struct {
	Owner string `json:"owner"`
	// Expiry is the instant the lease stops being valid, in Unix nanoseconds.
	Expiry int64 `json:"expiry"`
}

// storedLease is the part of a document read back from Elasticsearch.
type storedLease struct {
	SeqNo       int64 `json:"_seq_no"`
	PrimaryTerm int64 `json:"_primary_term"`
	Source      lease `json:"_source"`
}

// NewLock creates a lock over the given index. owner must be stable for the
// lifetime of the process and unique across processes sharing the backend.
// queryTimeout, when greater than zero, caps each Elasticsearch request the
// lock sends, the same way the client's query_timeout caps its own requests.
func NewLock(client Requester, index string, owner string, queryTimeout time.Duration) *Lock {
	return &Lock{
		client:       client,
		index:        index,
		owner:        owner,
		queryTimeout: queryTimeout,
		now:          time.Now,
	}
}

// Acquire acquires a lease of duration ttl around a given resource. A ttl of zero
// falls back to defaultTTL. The ttl also bounds the whole read and write, so an
// Elasticsearch call slower than the lease cannot leave Acquire returning a
// lease that has already run out.
func (l *Lock) Acquire(resource string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = defaultTTL
	}
	deadline := time.Now().Add(ttl)

	// Read before writing. A create-first attempt returns 409 on every refresh
	// once the lease exists, and the Elasticsearch client logs every non-2xx
	// response at error level, so a steady-state lock would emit an error and a
	// stack trace once per refresh interval.
	current, status, err := l.get(deadline, resource)
	if err != nil {
		return false, fmt.Errorf("failed to read the resource lock: %w", err)
	}
	switch status {
	case http.StatusOK:
		// A lease exists; the write below decides whether it is ours, expired,
		// or somebody else's.
	case http.StatusNotFound:
		// Nothing holds it, so the create arbitrates who gets it.
		return l.create(deadline, resource, ttl)
	default:
		return false, fmt.Errorf("failed to read the resource lock: unexpected status %d", status)
	}

	if current.Source.Owner != l.owner && !l.expired(current) {
		return false, nil
	}

	// Take over the expired lease, or extend our own. The expiry is stamped
	// here, after the read, so a slow read does not eat into the lease before
	// the write starts. The conditional write fails with 409 if another host
	// got there first.
	want := l.newLease(ttl)
	status, err = l.put(deadline, resource, want, current.SeqNo, current.PrimaryTerm, false)
	if err != nil {
		return false, fmt.Errorf("failed to update the resource lock: %w", err)
	}
	switch status {
	case http.StatusOK:
		return l.fresh(want), nil
	case http.StatusConflict, http.StatusNotFound:
		// Either another host won the conditional write, or the lease was
		// forfeited between the read and the write. Both are races lost cleanly
		// rather than errors, because the caller treats an error as a failed
		// acquisition.
		return false, nil
	default:
		return false, fmt.Errorf("failed to update the resource lock: unexpected status %d", status)
	}
}

// create writes a new lease document. op_type=create succeeds only while the
// document does not exist, so exactly one of the hosts racing for a free lease
// gets it and the others receive a conflict.
func (l *Lock) create(deadline time.Time, resource string, ttl time.Duration) (bool, error) {
	want := l.newLease(ttl)
	status, err := l.put(deadline, resource, want, 0, 0, true)
	if err != nil {
		return false, fmt.Errorf("failed to create the resource lock: %w", err)
	}
	switch status {
	case http.StatusCreated:
		return l.fresh(want), nil
	case http.StatusConflict:
		// Another host created the lease between the read and this write.
		return false, nil
	default:
		return false, fmt.Errorf("failed to create the resource lock: unexpected status %d", status)
	}
}

// Forfeit forfeits an existing lease around a given resource. Its requests are
// bounded by forfeitTimeout, and by queryTimeout when that is shorter, so a
// stalled cluster cannot hold up shutdown while Close forfeits the lease. A
// forfeit that times out leaves the lease to expire on its own, which other
// hosts already treat as unowned.
func (l *Lock) Forfeit(resource string) (bool, error) {
	deadline := time.Now().Add(forfeitTimeout)
	current, status, err := l.get(deadline, resource)
	if err != nil {
		return false, fmt.Errorf("failed to read the resource lock: %w", err)
	}
	switch status {
	case http.StatusOK: // handled below
	case http.StatusNotFound:
		return false, fmt.Errorf("failed to forfeit resource lock: %w", errLockOwnership)
	default:
		return false, fmt.Errorf("failed to read the resource lock: unexpected status %d", status)
	}

	if current.Source.Owner != l.owner {
		return false, fmt.Errorf("failed to forfeit resource lock: %w", errLockOwnership)
	}

	status, err = l.delete(deadline, resource, current.SeqNo, current.PrimaryTerm)
	if err != nil {
		return false, fmt.Errorf("failed to forfeit resource lock: %w", err)
	}
	switch status {
	case http.StatusOK:
		return true, nil
	case http.StatusConflict:
		return false, fmt.Errorf("failed to forfeit resource lock: %w", errLockOwnership)
	default:
		return false, fmt.Errorf("failed to forfeit resource lock: unexpected status %d", status)
	}
}

// expired reports whether the stored lease has run out.
func (l *Lock) expired(current *storedLease) bool {
	return current.Source.Expiry <= l.now().UnixNano()
}

// newLease stamps a lease that this host wants to hold for ttl from now.
func (l *Lock) newLease(ttl time.Duration) lease {
	return lease{
		Owner:  l.owner,
		Expiry: l.now().Add(ttl).UnixNano(),
	}
}

// fresh reports whether the lease is still unexpired once Elasticsearch has
// answered the write. A write slow enough to burn the whole ttl must not be
// reported as an acquisition.
func (l *Lock) fresh(want lease) bool {
	return want.Expiry > l.now().UnixNano()
}

// put writes the lease document. With create set it uses op_type=create, which
// only succeeds while the document does not exist. Otherwise it is a conditional
// write against the version the caller read.
func (l *Lock) put(deadline time.Time, resource string, body lease, seqNo, primaryTerm int64, create bool) (int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("failed to encode the lease document: %w", err)
	}
	endpoint := l.docPath(resource)
	if create {
		endpoint += "?op_type=create"
	} else {
		endpoint += fmt.Sprintf("?if_seq_no=%d&if_primary_term=%d", seqNo, primaryTerm)
	}
	return l.do(deadline, http.MethodPut, endpoint, payload)
}

// docPath builds the document path for a resource, escaping both the index and
// the document id so a name containing a separator or a query character cannot
// address a different document.
func (l *Lock) docPath(resource string) string {
	return url.PathEscape(l.index) + "/_doc/" + url.PathEscape(resource)
}

// get reads the lease document. Unlike the client's search helpers this keeps the
// document version, which is what the conditional write and delete need.
func (l *Lock) get(deadline time.Time, resource string) (*storedLease, int, error) {
	status, body, err := l.request(deadline, http.MethodGet, l.docPath(resource), nil)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	stored := &storedLease{}
	if err := json.Unmarshal(body, stored); err != nil {
		return nil, status, fmt.Errorf("failed to parse the lease document: %w", err)
	}
	return stored, status, nil
}

// delete removes the lease document if it is still the version the caller read.
func (l *Lock) delete(deadline time.Time, resource string, seqNo, primaryTerm int64) (int, error) {
	endpoint := fmt.Sprintf("%s?if_seq_no=%d&if_primary_term=%d", l.docPath(resource), seqNo, primaryTerm)
	return l.do(deadline, http.MethodDelete, endpoint, nil)
}

func (l *Lock) do(deadline time.Time, method, endpoint string, payload []byte) (int, error) {
	status, _, err := l.request(deadline, method, endpoint, payload)
	return status, err
}

// request sends one request with the resource path and returns the status code
// and body. A non-2xx status is not an error here: the caller reads 404 and 409 as
// answers. Each request gets the earlier of the caller's deadline and the lock's
// queryTimeout; the Elasticsearch client skips its own query_timeout once a
// request already carries a deadline, so the lock has to apply it itself.
func (l *Lock) request(deadline time.Time, method, endpoint string, payload []byte) (int, []byte, error) {
	var body io.Reader = http.NoBody
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	requestDeadline := deadline
	if l.queryTimeout > 0 {
		if timeoutDeadline := time.Now().Add(l.queryTimeout); timeoutDeadline.Before(requestDeadline) {
			requestDeadline = timeoutDeadline
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), requestDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "/"+endpoint, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.client.Perform(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("failed to read the response body: %w", err)
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		return resp.StatusCode, respBody, fmt.Errorf("request failed, status code: %d, body: %s", resp.StatusCode, string(respBody))
	}
	return resp.StatusCode, respBody, nil
}
