// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"fmt"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// pageRequest is the request for one page of a search that orders its rows by sort terms. It
// exists so that every such search validates a request, detects the last page and builds the
// token of the next page in the same way.
type pageRequest struct {
	// fingerprint identifies the query. The token of the next page carries it.
	fingerprint []byte
	sort        []sortTerm
	// after is the cursor that the token of the request carried. It is nil when the request
	// asks for the first page.
	after sortCursor
	size  uint32
}

// newPageRequest validates the pagination of a query whose rows are ordered by sort. It clamps
// the page size to maxSize, as the query service does, so that a caller that reaches the reader
// directly gets the same bound (RFC 0014 §4). The token is bound to the query's fingerprint,
// tagged by errorStatusFingerprint when filter tests the legacy error attribute for equality.
func newPageRequest(
	queryFingerprint func() ([]byte, error),
	filter *expression.Call,
	pagination tracestore.Pagination,
	sort []sortTerm,
	maxSize uint32,
) (pageRequest, error) {
	fingerprint, err := queryFingerprint()
	if err != nil {
		return pageRequest{}, err
	}
	fingerprint = errorStatusFingerprint(fingerprint, filter)
	page := pageRequest{
		fingerprint: fingerprint,
		sort:        sort,
		size:        min(pagination.PageSize, maxSize),
	}
	if pagination.PageToken != "" {
		raw, err := pagination.PageToken.Cursor(fingerprint)
		if err != nil {
			return pageRequest{}, err
		}
		if page.after, err = decodeSortCursor(raw, sort); err != nil {
			return pageRequest{}, err
		}
	}
	if page.size == 0 {
		return pageRequest{}, fmt.Errorf("%w: page size must be greater than 0", tracestore.ErrPaginationInvalid)
	}
	return page, nil
}

// rowLimit is the LIMIT of the statement that fetches the page. It is one row more than the
// page size, because a row beyond the page tells that another page exists.
func (p pageRequest) rowLimit() uint64 {
	return uint64(p.size) + 1
}

// cutPage returns the rows of the page from the rows that its statement returned, and the
// token that resumes the search after the last of them. The token is empty on the last page.
// cursorOf returns the sort values of a row, in the order of the page's sort terms.
func cutPage[T any](page pageRequest, rows []T, cursorOf func(T) sortCursor) ([]T, tracestore.PageToken, error) {
	if uint64(len(rows)) <= uint64(page.size) {
		return rows, "", nil
	}
	rows = rows[:page.size]
	token, err := tracestore.NewPageToken(page.fingerprint, cursorOf(rows[len(rows)-1]).encode())
	return rows, token, err
}
