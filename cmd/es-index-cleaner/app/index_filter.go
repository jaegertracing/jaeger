// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"regexp"
	"time"

	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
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
	// Go time layout of the date in the index names. When set, an index is
	// deleted once the whole period its name covers ended before DeleteBeforeThisDate.
	IndexDateLayout string
	// Indices created before this date will be deleted.
	DeleteBeforeThisDate time.Time
}

// Filter filters indices.
func (i *IndexFilter) Filter(indices []esclient.Index) []esclient.Index {
	if i.IndexDateLayout != "" && !i.Archive && !i.Rollover {
		return i.filterByPeriodEnd(indices)
	}
	indices = i.filterByPattern(indices)
	return filter.ByDate(indices, i.DeleteBeforeThisDate)
}

// filterByPeriodEnd keeps the indices named with IndexDateLayout whose period
// ended before DeleteBeforeThisDate. The creation date is not used, because a
// monthly or yearly index is created long before its last documents are written.
func (i *IndexFilter) filterByPeriodEnd(indices []esclient.Index) []esclient.Index {
	period, err := config.LayoutRolloverPeriod(i.IndexDateLayout)
	if err != nil {
		return nil
	}
	reg := regexp.MustCompile(fmt.Sprintf("^%sjaeger-(?:span|service|dependencies|sampling)-(.+)$", regexp.QuoteMeta(i.IndexPrefix)))
	var filtered []esclient.Index
	for _, in := range indices {
		m := reg.FindStringSubmatch(in.Index)
		if m == nil || i.inWriteAlias(in) {
			continue
		}
		date, err := time.Parse(i.IndexDateLayout, m[1])
		if err != nil {
			continue
		}
		periodEnd := period.Add(period.Start(date), 1)
		if !periodEnd.After(i.DeleteBeforeThisDate) {
			filtered = append(filtered, in)
		}
	}
	return filtered
}

// inWriteAlias reports whether the index is behind a write alias, so it is still being written to.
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
		if reg.MatchString(in.Index) {
			// index in write alias cannot be removed
			if i.inWriteAlias(in) {
				continue
			}
			filtered = append(filtered, in)
		}
	}
	return filtered
}
