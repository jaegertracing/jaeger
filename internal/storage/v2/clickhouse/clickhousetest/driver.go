// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhousetest

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

type TestRows interface {
	driver.Rows
	Reset()
}

type QueryResponse struct {
	Rows TestRows
	Err  error
}

func (r *QueryResponse) Reset() {
	if r.Rows != nil {
		r.Rows.Reset()
	}
}

type BatchResponse struct {
	Batch *Batch
	Err   error
}

// Driver is a test double for driver.Conn, which is an interface to manage connections to a ClickHouse database.
// It returns pre-configured response entries matched by query substring.
type Driver struct {
	driver.Conn

	QueryResponses map[string]*QueryResponse
	// QuerySequences maps a query substring to responses returned in call order: each call
	// consumes the next response, and the last one repeats. It is meant for tests where the
	// same query text runs several times and needs a different result per call.
	QuerySequences     map[string][]*QueryResponse
	querySequenceIndex map[string]int
	BatchResponses     map[string]*BatchResponse
	// RecordedQueries and RecordedArgs hold every query and batch statement in call order, and
	// the arguments of each query. A batch statement records nil arguments.
	RecordedQueries []string
	RecordedArgs    [][]any
}

func (d *Driver) Query(_ context.Context, query string, args ...any) (driver.Rows, error) {
	d.RecordedQueries = append(d.RecordedQueries, query)
	d.RecordedArgs = append(d.RecordedArgs, args)

	// Normalize whitespace so substring matching works regardless of indentation. When
	// several keys match, the longest one wins, so a more specific query text (e.g. one
	// with extra predicates) can be given its own response deterministically. Ties between
	// equal-length matches are broken by key order, so map iteration order never decides.
	normalized := strings.Join(strings.Fields(query), " ")
	best := -1
	var matched *QueryResponse
	for _, querySubstring := range slices.Sorted(maps.Keys(d.QueryResponses)) {
		normalizedSubstring := strings.Join(strings.Fields(querySubstring), " ")
		if strings.Contains(normalized, normalizedSubstring) && len(normalizedSubstring) > best {
			best = len(normalizedSubstring)
			matched = d.QueryResponses[querySubstring]
		}
	}
	var sequenceKey string
	sequenceMatched := false
	for _, querySubstring := range slices.Sorted(maps.Keys(d.QuerySequences)) {
		responses := d.QuerySequences[querySubstring]
		normalizedSubstring := strings.Join(strings.Fields(querySubstring), " ")
		if len(responses) > 0 && strings.Contains(normalized, normalizedSubstring) && len(normalizedSubstring) > best {
			best = len(normalizedSubstring)
			matched = nil
			sequenceKey = querySubstring
			sequenceMatched = true
		}
	}
	if sequenceMatched {
		if d.querySequenceIndex == nil {
			d.querySequenceIndex = map[string]int{}
		}
		responses := d.QuerySequences[sequenceKey]
		i := d.querySequenceIndex[sequenceKey]
		if i >= len(responses) {
			// The last response repeats with a fresh cursor, so a repeated call yields its
			// rows again instead of an exhausted row set.
			i = len(responses) - 1
			responses[i].Reset()
		}
		d.querySequenceIndex[sequenceKey] = i + 1
		matched = responses[i]
	}
	if matched != nil {
		return matched.Rows, matched.Err
	}

	return nil, nil
}

func (d *Driver) PrepareBatch(
	_ context.Context,
	query string,
	_ ...driver.PrepareBatchOption,
) (driver.Batch, error) {
	d.RecordedQueries = append(d.RecordedQueries, query)
	d.RecordedArgs = append(d.RecordedArgs, nil)

	// Normalize whitespace so substring matching works regardless of indentation.
	normalized := strings.Join(strings.Fields(query), " ")
	for querySubstring, response := range d.BatchResponses {
		normalizedSubstring := strings.Join(strings.Fields(querySubstring), " ")
		if strings.Contains(normalized, normalizedSubstring) {
			return response.Batch, response.Err
		}
	}

	return nil, nil
}

// Batch is a test double for driver.Batch, which is an interface
// to allow inserting multiple rows in a single operation.
type Batch struct {
	driver.Batch
	Appended   [][]any
	AppendErr  error
	SendCalled bool
	SendErr    error
}

func (b *Batch) Append(v ...any) error {
	if b.AppendErr != nil {
		return b.AppendErr
	}
	b.Appended = append(b.Appended, v)
	return nil
}

func (b *Batch) Send() error {
	if b.SendErr != nil {
		return b.SendErr
	}
	b.SendCalled = true
	return nil
}

func (*Batch) Close() error {
	return nil
}

// Rows is a generic test double for driver.Rows, which is an interface representing a query response.
type Rows[T any] struct {
	driver.Rows

	Data     []T
	Index    int
	ScanErr  error
	ScanFn   func(dest any, src T) error
	CloseErr error
	RowsErr  error
	// Closed reports whether Close was called.
	Closed bool
}

func (r *Rows[T]) Reset() {
	r.Index = 0
}

func (r *Rows[T]) Close() error {
	r.Closed = true
	return r.CloseErr
}

func (r *Rows[T]) Err() error {
	return r.RowsErr
}

func (r *Rows[T]) Next() bool {
	if r.Index >= len(r.Data) {
		return false
	}
	r.Index++
	return true
}

func (r *Rows[T]) ScanStruct(dest any) error {
	if r.ScanErr != nil {
		return r.ScanErr
	}
	if r.Index <= 0 || r.Index > len(r.Data) {
		return errors.New("no more rows")
	}
	if r.ScanFn == nil {
		return errors.New("scanFn is not provided")
	}
	return r.ScanFn(dest, r.Data[r.Index-1])
}

func (r *Rows[T]) Scan(dest ...any) error {
	if r.ScanErr != nil {
		return r.ScanErr
	}
	if r.Index <= 0 || r.Index > len(r.Data) {
		return errors.New("no more rows")
	}
	if r.ScanFn == nil {
		return errors.New("scanFn is not provided")
	}
	return r.ScanFn(dest, r.Data[r.Index-1])
}
