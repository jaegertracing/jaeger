// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"regexp"
	"time"

	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/filter"
)

// IndexFilter holds configuration for index filtering.
type IndexFilter struct {
	// Index prefix.
	IndexPrefix string
	// Separator between date fragments.
	IndexDateSeparator string
	// Whether to filter archive indices.
	Archive bool
	// Whether to filter rollover indices.
	Rollover bool
	// Indices created before this date will be deleted. With DateLayout set,
	// an index is deleted once the period it covers ends at or before this date.
	DeleteBeforeThisDate time.Time
	// DateLayout, when set, is the date layout of the periodic index names.
	// Indices are then matched by that layout and judged by the end of the
	// period in their name, so a monthly or yearly index is kept until all of
	// its data is past the retention. Not used with Archive or Rollover.
	DateLayout *DateLayout
}

// Filter filters indices.
func (i *IndexFilter) Filter(indices []esclient.Index) []esclient.Index {
	if i.DateLayout != nil && !i.Archive && !i.Rollover {
		return i.filterByPeriodEnd(indices)
	}
	indices = i.filterByPattern(indices)
	return filter.ByDate(indices, i.DeleteBeforeThisDate)
}

// filterByPeriodEnd returns the periodic indices whose whole period ends at or
// before DeleteBeforeThisDate. The pattern is anchored at both ends, so a
// monthly layout does not pick up daily indices that share the same prefix.
func (i *IndexFilter) filterByPeriodEnd(indices []esclient.Index) []esclient.Index {
	reg := regexp.MustCompile(fmt.Sprintf("^%sjaeger-(?:span|service|dependencies|sampling)-(%s)$",
		regexp.QuoteMeta(i.IndexPrefix), i.DateLayout.pattern))
	var filtered []esclient.Index
	for _, in := range indices {
		m := reg.FindStringSubmatch(in.Index)
		if m == nil || i.inWriteAlias(in) {
			continue
		}
		end, ok := i.DateLayout.periodEnd(m[1])
		if ok && !end.After(i.DeleteBeforeThisDate) {
			filtered = append(filtered, in)
		}
	}
	return filtered
}

// inWriteAlias reports whether the index is behind a write alias; such an
// index cannot be removed.
func (i *IndexFilter) inWriteAlias(in esclient.Index) bool {
	return in.Aliases[i.IndexPrefix+"jaeger-span-write"] ||
		in.Aliases[i.IndexPrefix+"jaeger-service-write"] ||
		in.Aliases[i.IndexPrefix+"jaeger-span-archive-write"] ||
		in.Aliases[i.IndexPrefix+"jaeger-dependencies-write"] ||
		in.Aliases[i.IndexPrefix+"jaeger-sampling-write"]
}

func (i *IndexFilter) filterByPattern(indices []esclient.Index) []esclient.Index {
	// The prefix is user input and may carry characters that are legal in an
	// index name but meaningful in a regular expression ('.', '+', '(' ...).
	prefix := regexp.QuoteMeta(i.IndexPrefix)
	var reg *regexp.Regexp
	switch {
	case i.Archive:
		// archive works only for rollover
		reg = regexp.MustCompile(fmt.Sprintf("^%sjaeger-span-archive-\\d{6}", prefix))
	case i.Rollover:
		reg = regexp.MustCompile(fmt.Sprintf("^%sjaeger-(span|service|dependencies|sampling)-\\d{6}", prefix))
	default:
		reg = regexp.MustCompile(fmt.Sprintf("^%sjaeger-(span|service|dependencies|sampling)-\\d{4}%s\\d{2}%s\\d{2}", prefix, i.IndexDateSeparator, i.IndexDateSeparator))
	}

	var filtered []esclient.Index
	for _, in := range indices {
		if reg.MatchString(in.Index) && !i.inWriteAlias(in) {
			filtered = append(filtered, in)
		}
	}
	return filtered
}
