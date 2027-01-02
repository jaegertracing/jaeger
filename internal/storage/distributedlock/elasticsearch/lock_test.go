// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/distributedlock"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

var _ distributedlock.Lock = (*Lock)(nil)

const testIndex = "jaeger-leases"

const errVersionConflict = `{"error":{"type":"version_conflict_engine_exception","reason":"[x]: version conflict"},"status":409}`

// fakeDoc is one lease document held by the fake cluster.
type fakeDoc struct {
	seqNo       int64
	primaryTerm int64
	body        lease
}

// fakeES speaks the subset of the document API the lock uses: conditional create,
// versioned update and delete, and read-by-id. Every request is recorded so tests
// can assert how the lock asked for the write.
type fakeES struct {
	mu    sync.Mutex
	docs  map[string]*fakeDoc
	paths []string
	// Per-operation overrides answer the given status instead of doing the work.
	createStatus int
	updateStatus int
	getStatus    int
	deleteStatus int
	badBody      bool
}

func newFakeES() *fakeES {
	return &fakeES{docs: map[string]*fakeDoc{}}
}

func (f *fakeES) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.paths...)
}

// reset forgets the requests recorded so far, so a test can assert on the
// requests of a later operation only.
func (f *fakeES) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = nil
}

// SetDoc seeds a lease as if another host had written it.
func (f *fakeES) SetDoc(resource, owner string, expiry time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs[resource] = &fakeDoc{
		primaryTerm: 1,
		body:        lease{Owner: owner, Expiry: expiry.UnixNano()},
	}
}

func (f *fakeES) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.paths = append(f.paths, r.Method+" "+r.URL.RequestURI())
	id := strings.TrimPrefix(r.URL.Path, "/"+testIndex+"/_doc/")
	if id == r.URL.Path || id == "" {
		http.Error(w, "unexpected path", http.StatusTeapot)
		return
	}
	query := r.URL.Query()
	doc := f.docs[id]

	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var incoming lease
		if err := json.Unmarshal(body, &incoming); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if query.Get("op_type") == "create" {
			if f.createStatus != 0 {
				w.WriteHeader(f.createStatus)
				return
			}
			if doc != nil {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(errVersionConflict))
				return
			}
			f.docs[id] = &fakeDoc{primaryTerm: 1, body: incoming}
			w.WriteHeader(http.StatusCreated)
			return
		}
		if f.updateStatus != 0 {
			w.WriteHeader(f.updateStatus)
			return
		}
		if doc == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if strconv.FormatInt(doc.seqNo, 10) != query.Get("if_seq_no") ||
			strconv.FormatInt(doc.primaryTerm, 10) != query.Get("if_primary_term") {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(errVersionConflict))
			return
		}
		doc.seqNo++
		doc.body = incoming
		_, _ = w.Write([]byte(`{"result":"updated"}`))

	case http.MethodGet:
		if f.getStatus != 0 {
			w.WriteHeader(f.getStatus)
			return
		}
		if doc == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"found":false}`))
			return
		}
		if f.badBody {
			_, _ = w.Write([]byte(`not json`))
			return
		}
		body, err := json.Marshal(map[string]any{
			"_seq_no":       doc.seqNo,
			"_primary_term": doc.primaryTerm,
			"found":         true,
			"_source":       doc.body,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)

	case http.MethodDelete:
		if f.deleteStatus != 0 {
			w.WriteHeader(f.deleteStatus)
			return
		}
		if doc == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if strconv.FormatInt(doc.seqNo, 10) != query.Get("if_seq_no") ||
			strconv.FormatInt(doc.primaryTerm, 10) != query.Get("if_primary_term") {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(errVersionConflict))
			return
		}
		delete(f.docs, id)
		_, _ = w.Write([]byte(`{"result":"deleted"}`))

	default:
		http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
	}
}

// requester adapts an httptest server to the Requester the lock expects: the lock
// builds relative URLs, the way the real Elasticsearch client does.
type requester struct {
	url    *url.URL
	client *http.Client
}

func (r requester) Perform(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = r.url.Scheme
	req.URL.Host = r.url.Host
	return r.client.Do(req)
}

// failingRequester stands in for a backend the transport cannot reach.
type failingRequester struct{}

func (failingRequester) Perform(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

// clock is the fixed clock every lock test runs on. Seeded leases must be
// expressed relative to it, never to time.Now(), or a document that is expired
// today becomes unexpired tomorrow and the test flips.
type clock struct{ at time.Time }

var testNow = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

func (c *clock) now() time.Time { return c.at }

func newTestLock(t *testing.T, es *fakeES, owner string) (*Lock, *clock) {
	t.Helper()
	return newTestLockAt(t, es, owner, &clock{at: testNow})
}

// newTestLockAt builds a lock over the given clock, so two locks in one test can be
// held to the same notion of time.
func newTestLockAt(t *testing.T, es *fakeES, owner string, clk *clock) (*Lock, *clock) {
	t.Helper()
	server := httptest.NewServer(es)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	lock := NewLock(requester{url: u, client: server.Client()}, testIndex, owner, 0)
	lock.now = clk.now
	return lock, clk
}

// hookRequester runs after each request finishes, so a test can move the clock
// during a read or a write the way a slow Elasticsearch response would.
type hookRequester struct {
	inner Requester
	after func(*http.Request)
}

func (h hookRequester) Perform(req *http.Request) (*http.Response, error) {
	resp, err := h.inner.Perform(req)
	if h.after != nil {
		h.after(req)
	}
	return resp, err
}

func TestLock_AcquireComputesExpiryAfterRead(t *testing.T) {
	es := newFakeES()
	lock, clk := newTestLock(t, es, "host-a")
	lock.client = hookRequester{
		inner: lock.client,
		after: func(req *http.Request) {
			if req.Method == http.MethodGet {
				// The read alone ate two seconds of lease time.
				clk.at = clk.at.Add(2 * time.Second)
			}
		},
	}

	acquired, err := lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)
	assert.Equal(t, clk.at.Add(30*time.Second).UnixNano(), es.docs["sampling_lock"].body.Expiry)
}

func TestLock_AcquireRejectsLeaseThatExpiredDuringWrite(t *testing.T) {
	es := newFakeES()
	lock, clk := newTestLock(t, es, "host-a")
	lock.client = hookRequester{
		inner: lock.client,
		after: func(req *http.Request) {
			if req.Method == http.MethodPut {
				// The write succeeded on the server, but the response arrived
				// after the lease had already run out.
				clk.at = clk.at.Add(defaultTTL + time.Second)
			}
		},
	}

	acquired, err := lock.Acquire("sampling_lock", defaultTTL)
	require.NoError(t, err)
	assert.False(t, acquired)
	require.Contains(t, es.docs, "sampling_lock")
}

func TestLock_AcquireOnFreeResourceCreatesLease(t *testing.T) {
	es := newFakeES()
	lock, clk := newTestLock(t, es, "host-a")

	acquired, err := lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	stored := es.docs["sampling_lock"]
	require.NotNil(t, stored)
	assert.Equal(t, "host-a", stored.body.Owner)
	assert.Equal(t, clk.at.Add(30*time.Second).UnixNano(), stored.body.Expiry)
	assert.Equal(t, []string{
		"GET /jaeger-leases/_doc/sampling_lock",
		"PUT /jaeger-leases/_doc/sampling_lock?op_type=create",
	}, es.recorded())
}

func TestLock_AcquireRefreshDoesNotUseCreate(t *testing.T) {
	es := newFakeES()
	lock, _ := newTestLock(t, es, "host-a")

	acquired, err := lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	es.reset()
	acquired, err = lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	// Before the read-first change every refresh began with op_type=create,
	// returned 409 and made the Elasticsearch client log an error with a stack
	// trace once per refresh. The extension logs at error level, so that spam is
	// a real regression, not cosmetics.
	requests := es.recorded()
	require.Len(t, requests, 2)
	assert.Equal(t, "GET /jaeger-leases/_doc/sampling_lock", requests[0])
	assert.Contains(t, requests[1], "if_seq_no=")
	assert.NotContains(t, requests[0], "op_type=create")
	assert.NotContains(t, requests[1], "op_type=create")
}

func TestLock_AcquireFallsBackToDefaultTTL(t *testing.T) {
	es := newFakeES()
	lock, clk := newTestLock(t, es, "host-a")

	acquired, err := lock.Acquire("sampling_lock", 0)
	require.NoError(t, err)
	require.True(t, acquired)
	assert.Equal(t, clk.at.Add(defaultTTL).UnixNano(), es.docs["sampling_lock"].body.Expiry)
}

func TestLock_AcquireFailsWhileAnotherHostHoldsTheLease(t *testing.T) {
	es := newFakeES()
	holder, _ := newTestLock(t, es, "host-a")
	contender, _ := newTestLock(t, es, "host-b")

	acquired, err := holder.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	acquired, err = contender.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	assert.False(t, acquired)
	assert.Equal(t, "host-a", es.docs["sampling_lock"].body.Owner)
	assert.Equal(t, int64(0), es.docs["sampling_lock"].seqNo, "the losing host must not write")
}

func TestLock_AcquireExtendsOwnLease(t *testing.T) {
	es := newFakeES()
	lock, clk := newTestLock(t, es, "host-a")

	acquired, err := lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	clk.at = clk.at.Add(10 * time.Second)
	acquired, err = lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	stored := es.docs["sampling_lock"]
	assert.Equal(t, int64(1), stored.seqNo, "the extension is a conditional update")
	assert.Equal(t, clk.at.Add(30*time.Second).UnixNano(), stored.body.Expiry)
	assert.Equal(t,
		"PUT /jaeger-leases/_doc/sampling_lock?if_seq_no=0&if_primary_term=1",
		es.recorded()[len(es.recorded())-1])
}

func TestLock_AcquireTakesOverExpiredLease(t *testing.T) {
	es := newFakeES()
	first, clk := newTestLock(t, es, "host-a")
	second, _ := newTestLockAt(t, es, "host-b", clk)

	acquired, err := first.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	clk.at = clk.at.Add(31 * time.Second)
	acquired, err = second.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)
	assert.Equal(t, "host-b", es.docs["sampling_lock"].body.Owner)
}

func TestLock_AcquireLosesTheRaceForAnExpiredLease(t *testing.T) {
	es := newFakeES()
	first, clk := newTestLock(t, es, "host-a")
	second, _ := newTestLockAt(t, es, "host-b", clk)

	acquired, err := first.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	clk.at = clk.at.Add(31 * time.Second)
	// Another host rewrites the lease between this host's read and its write.
	es.updateStatus = http.StatusConflict
	acquired, err = second.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	assert.False(t, acquired)
}

func TestLock_AcquireTreatsAVanishedLeaseAsNotAcquired(t *testing.T) {
	es := newFakeES()
	lock, _ := newTestLock(t, es, "host-b")

	// The create conflicts, then the lease is gone by the time it is read.
	es.createStatus = http.StatusConflict
	acquired, err := lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)
	assert.False(t, acquired)
}

func TestLock_AcquireErrors(t *testing.T) {
	expired := testNow.Add(-time.Hour)
	tests := []struct {
		name    string
		setup   func(*fakeES)
		wantErr string
	}{
		{
			name:    "create answers a server error",
			setup:   func(es *fakeES) { es.createStatus = http.StatusInternalServerError },
			wantErr: "failed to create the resource lock",
		},
		{
			name:    "create answers an unexpected status",
			setup:   func(es *fakeES) { es.createStatus = http.StatusForbidden },
			wantErr: "unexpected status 403",
		},
		{
			name: "existing lease cannot be read",
			setup: func(es *fakeES) {
				es.SetDoc("sampling_lock", "host-a", expired)
				es.getStatus = http.StatusInternalServerError
			},
			wantErr: "failed to read the resource lock",
		},
		{
			name: "read answers an unexpected status",
			setup: func(es *fakeES) {
				es.SetDoc("sampling_lock", "host-a", expired)
				es.getStatus = http.StatusForbidden
			},
			wantErr: "unexpected status 403",
		},
		{
			name: "read answers malformed json",
			setup: func(es *fakeES) {
				es.SetDoc("sampling_lock", "host-a", expired)
				es.badBody = true
			},
			wantErr: "failed to parse the lease document",
		},
		{
			name: "conditional update answers a server error",
			setup: func(es *fakeES) {
				es.SetDoc("sampling_lock", "host-a", expired)
				es.updateStatus = http.StatusInternalServerError
			},
			wantErr: "failed to update the resource lock",
		},
		{
			name: "conditional update answers an unexpected status",
			setup: func(es *fakeES) {
				es.SetDoc("sampling_lock", "host-a", expired)
				es.updateStatus = http.StatusBadRequest
			},
			wantErr: "unexpected status 400",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			es := newFakeES()
			lock, _ := newTestLock(t, es, "host-b")
			tt.setup(es)
			acquired, err := lock.Acquire("sampling_lock", 30*time.Second)
			require.ErrorContains(t, err, tt.wantErr)
			assert.False(t, acquired)
		})
	}
}

func TestLock_AcquireReturnsTransportErrors(t *testing.T) {
	lock := NewLock(failingRequester{}, testIndex, "host-a", 0)
	acquired, err := lock.Acquire("sampling_lock", time.Second)
	require.ErrorContains(t, err, "connection refused")
	assert.False(t, acquired)
}

func TestLock_ForfeitDeletesOwnLease(t *testing.T) {
	es := newFakeES()
	lock, _ := newTestLock(t, es, "host-a")

	_, err := lock.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)

	forfeited, err := lock.Forfeit("sampling_lock")
	require.NoError(t, err)
	assert.True(t, forfeited)
	assert.NotContains(t, es.docs, "sampling_lock")
	assert.Equal(t, "DELETE /jaeger-leases/_doc/sampling_lock?if_seq_no=0&if_primary_term=1",
		es.recorded()[len(es.recorded())-1])
}

func TestLock_ForfeitFailsForAnotherHost(t *testing.T) {
	es := newFakeES()
	holder, _ := newTestLock(t, es, "host-a")
	other, _ := newTestLock(t, es, "host-b")

	_, err := holder.Acquire("sampling_lock", 30*time.Second)
	require.NoError(t, err)

	forfeited, err := other.Forfeit("sampling_lock")
	require.ErrorIs(t, err, errLockOwnership)
	assert.False(t, forfeited)
	assert.Contains(t, es.docs, "sampling_lock")
}

func TestLock_ForfeitFailsWhenTheLeaseIsGone(t *testing.T) {
	es := newFakeES()
	lock, _ := newTestLock(t, es, "host-a")

	forfeited, err := lock.Forfeit("sampling_lock")
	require.ErrorIs(t, err, errLockOwnership)
	assert.False(t, forfeited)
}

func TestLock_ForfeitErrors(t *testing.T) {
	tests := []struct {
		name    string
		seed    bool
		setup   func(*fakeES)
		wantErr string
	}{
		{
			name: "read answers a server error",
			setup: func(es *fakeES) {
				es.getStatus = http.StatusInternalServerError
			},
			wantErr: "failed to read the resource lock",
		},
		{
			name: "read answers an unexpected status",
			setup: func(es *fakeES) {
				es.getStatus = http.StatusForbidden
			},
			wantErr: "unexpected status 403",
		},
		{
			name: "the lease was extended elsewhere",
			seed: true,
			setup: func(es *fakeES) {
				es.deleteStatus = http.StatusConflict
			},
			wantErr: errLockOwnership.Error(),
		},
		{
			name: "delete answers a server error",
			seed: true,
			setup: func(es *fakeES) {
				es.deleteStatus = http.StatusInternalServerError
			},
			wantErr: "failed to forfeit resource lock",
		},
		{
			name: "delete answers an unexpected status",
			seed: true,
			setup: func(es *fakeES) {
				es.deleteStatus = http.StatusBadRequest
			},
			wantErr: "unexpected status 400",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			es := newFakeES()
			lock, _ := newTestLock(t, es, "host-a")
			if tt.seed {
				es.SetDoc("sampling_lock", "host-a", testNow.Add(time.Hour))
			}
			tt.setup(es)
			forfeited, err := lock.Forfeit("sampling_lock")
			require.ErrorContains(t, err, tt.wantErr)
			assert.False(t, forfeited)
		})
	}
}

func TestLock_ForfeitReturnsTransportErrors(t *testing.T) {
	lock := NewLock(failingRequester{}, testIndex, "host-a", 0)
	forfeited, err := lock.Forfeit("sampling_lock")
	require.ErrorContains(t, err, "failed to read the resource lock")
	assert.False(t, forfeited)
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}

// slowRequester stands in for an Elasticsearch endpoint that accepts the
// request and never answers, until the request context ends.
type slowRequester struct{}

func (slowRequester) Perform(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestLock_AcquireAppliesQueryTimeout(t *testing.T) {
	lock := NewLock(slowRequester{}, testIndex, "host-a", 50*time.Millisecond)

	start := time.Now()
	acquired, err := lock.Acquire("sampling_lock", 10*time.Second)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.False(t, acquired)
	assert.Less(t, elapsed, 2*time.Second, "queryTimeout must fire well before the 10s lease ttl")
}

func TestLock_ForfeitIsBounded(t *testing.T) {
	lock := NewLock(slowRequester{}, testIndex, "host-a", 50*time.Millisecond)

	start := time.Now()
	forfeited, err := lock.Forfeit("sampling_lock")
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.False(t, forfeited)
	assert.Less(t, elapsed, 2*time.Second, "Forfeit must return even when Elasticsearch never answers")
}
