// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"fmt"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// pageRequest is the request for one page of a search that orders its rows by sort terms. The
// span search and the paginated trace search share it, so that both admit a request, detect
// the last page and build the token of the next page in the same way.
type pageRequest struct {
	// fingerprint identifies the query. The token of the next page carries it.
	fingerprint []byte
	sort        []sortTerm
	// after is the cursor that the token of the request carried. It is nil when the request
	// asks for the first page.
	after sortCursor
	size  uint32
}

// newPageRequest admits the pagination of a query whose rows are ordered by sort. It refuses a
// token that belongs to another query, and clamps the page size to maxSize. The query service
// clamps the page size as well, and a caller that reaches the reader directly gets the same
// bound (RFC 0014 §4).
func newPageRequest(
	queryFingerprint func() ([]byte, error),
	pagination tracestore.Pagination,
	sort []sortTerm,
	maxSize uint32,
) (pageRequest, error) {
	fingerprint, err := queryFingerprint()
	if err != nil {
		return pageRequest{}, err
	}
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
func cutPage[T any](p pageRequest, rows []T, cursorOf func(T) sortCursor) ([]T, tracestore.PageToken, error) {
	if uint64(len(rows)) <= uint64(p.size) {
		return rows, "", nil
	}
	rows = rows[:p.size]
	token, err := tracestore.NewPageToken(p.fingerprint, cursorOf(rows[len(rows)-1]).encode())
	return rows, token, err
}
