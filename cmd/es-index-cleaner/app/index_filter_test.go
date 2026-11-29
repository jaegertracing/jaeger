// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
)

func TestIndexFilter(t *testing.T) {
	runIndexFilterTest(t, "")
}

func TestIndexFilterWithPrefix(t *testing.T) {
	runIndexFilterTest(t, "tenant1-")
}

func runIndexFilterTest(t *testing.T, prefix string) {
	time20200807 := time.Date(2020, time.August, 6, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	indices := []esclient.Index{
		{
			Index:        prefix + "jaeger-span-2020-08-06",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-span-2020-08-05",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-service-2020-08-06",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-service-2020-08-05",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-dependencies-2020-08-06",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-dependencies-2020-08-05",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-sampling-2020-08-06",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-sampling-2020-08-05",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-span-archive",
			CreationTime: time.Date(2020, time.August, 1, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        prefix + "jaeger-span-000001",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				prefix + "jaeger-span-read": true,
			},
		},
		{
			Index:        prefix + "jaeger-span-000002",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				prefix + "jaeger-span-read":  true,
				prefix + "jaeger-span-write": true,
			},
		},
		{
			Index:        prefix + "jaeger-service-000001",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				prefix + "jaeger-service-read": true,
			},
		},
		{
			Index:        prefix + "jaeger-service-000002",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				prefix + "jaeger-service-read":  true,
				prefix + "jaeger-service-write": true,
			},
		},
		{
			Index:        prefix + "jaeger-span-archive-000001",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				prefix + "jaeger-span-archive-read": true,
			},
		},
		{
			Index:        prefix + "jaeger-span-archive-000002",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				prefix + "jaeger-span-archive-read":  true,
				prefix + "jaeger-span-archive-write": true,
			},
		},
		{
			Index:        "other-jaeger-span-2020-08-05",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        "other-jaeger-service-2020-08-06",
			CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        "other-bar-jaeger-span-000002",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				"other-jaeger-span-read":  true,
				"other-jaeger-span-write": true,
			},
		},
		{
			Index:        "otherfoo-jaeger-span-archive",
			CreationTime: time.Date(2020, time.August, 1, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        "foo-jaeger-span-archive-000001",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases: map[string]bool{
				"foo-jaeger-span-archive-read": true,
			},
		},
	}

	tests := []struct {
		name     string
		filter   *IndexFilter
		expected []esclient.Index
	}{
		{
			name: "normal indices, remove older than 2 days",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              false,
				Rollover:             false,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(2)),
			},
		},
		{
			name: "normal indices, remove older 1 days",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              false,
				Rollover:             false,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(1)),
			},
			expected: []esclient.Index{
				{
					Index:        prefix + "jaeger-span-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-service-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-dependencies-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-sampling-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
			},
		},
		{
			name: "normal indices, remove older 0 days - it should remove all indices",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              false,
				Rollover:             false,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(0)),
			},
			expected: []esclient.Index{
				{
					Index:        prefix + "jaeger-span-2020-08-06",
					CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-span-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-service-2020-08-06",
					CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-service-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-dependencies-2020-08-06",
					CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-dependencies-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-sampling-2020-08-06",
					CreationTime: time.Date(2020, time.August, 6, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
				{
					Index:        prefix + "jaeger-sampling-2020-08-05",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases:      map[string]bool{},
				},
			},
		},
		{
			name: "archive indices, remove older 1 days - archive works only for rollover",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              true,
				Rollover:             false,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(1)),
			},
			expected: []esclient.Index{
				{
					Index:        prefix + "jaeger-span-archive-000001",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases: map[string]bool{
						prefix + "jaeger-span-archive-read": true,
					},
				},
			},
		},
		{
			name: "rollover indices, remove older 1 days",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              false,
				Rollover:             true,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(1)),
			},
			expected: []esclient.Index{
				{
					Index:        prefix + "jaeger-span-000001",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases: map[string]bool{
						prefix + "jaeger-span-read": true,
					},
				},
				{
					Index:        prefix + "jaeger-service-000001",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases: map[string]bool{
						prefix + "jaeger-service-read": true,
					},
				},
			},
		},
		{
			name: "rollover indices, remove older 0 days, index in write alias cannot be removed",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              false,
				Rollover:             true,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(0)),
			},
			expected: []esclient.Index{
				{
					Index:        prefix + "jaeger-span-000001",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases: map[string]bool{
						prefix + "jaeger-span-read": true,
					},
				},
				{
					Index:        prefix + "jaeger-service-000001",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases: map[string]bool{
						prefix + "jaeger-service-read": true,
					},
				},
			},
		},
		{
			name: "rollover archive indices, remove older 1 days",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              true,
				Rollover:             true,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(1)),
			},
			expected: []esclient.Index{
				{
					Index:        prefix + "jaeger-span-archive-000001",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases: map[string]bool{
						prefix + "jaeger-span-archive-read": true,
					},
				},
			},
		},
		{
			name: "rollover archive indices, remove older 0 days, index in write alias cannot be removed",
			filter: &IndexFilter{
				IndexPrefix:          prefix,
				IndexDateSeparator:   "-",
				Archive:              true,
				Rollover:             true,
				DeleteBeforeThisDate: time20200807.Add(-time.Hour * 24 * time.Duration(0)),
			},
			expected: []esclient.Index{
				{
					Index:        prefix + "jaeger-span-archive-000001",
					CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
					Aliases: map[string]bool{
						prefix + "jaeger-span-archive-read": true,
					},
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			indices := test.filter.Filter(indices)
			assert.Equal(t, test.expected, indices)
		})
	}
}

// Elasticsearch allows '.', '+', '(' and ')' in index names, and the prefix is
// interpolated into a regular expression, so a prefix carrying any of them
// must still match only its own indices.
func TestIndexFilterWithRegexMetaPrefix(t *testing.T) {
	runIndexFilterTest(t, "v1.0+(eu)-")
}

// A prefix that is not a valid regular expression on its own must not crash
// the cleaner; it must match its own indices like any other prefix.
func TestIndexFilterWithUnbalancedPrefix(t *testing.T) {
	filter := &IndexFilter{
		IndexPrefix:          "team(a-",
		IndexDateSeparator:   "-",
		DeleteBeforeThisDate: time.Date(2020, time.August, 7, 0, 0, 0, 0, time.UTC),
	}
	indices := []esclient.Index{
		{
			Index:        "team(a-jaeger-span-2020-08-05",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
		{
			Index:        "other-jaeger-span-2020-08-05",
			CreationTime: time.Date(2020, time.August, 5, 15, 0, 0, 0, time.UTC),
			Aliases:      map[string]bool{},
		},
	}
	assert.Equal(t, indices[:1], filter.Filter(indices))
}

func periodicIndex(name string, created time.Time, aliases ...string) esclient.Index {
	in := esclient.Index{Index: name, CreationTime: created, Aliases: map[string]bool{}}
	for _, a := range aliases {
		in.Aliases[a] = true
	}
	return in
}

func indexNames(indices []esclient.Index) []string {
	var names []string
	for _, in := range indices {
		names = append(names, in.Index)
	}
	return names
}

// With a date layout, an index is deleted only once the whole period in its
// name is past the cutoff, not when its creation time is.
func TestIndexFilterByDateLayout(t *testing.T) {
	created := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		layout   string
		prefix   string
		cutoff   time.Time
		indices  []esclient.Index
		expected []string
	}{
		{
			name:   "monthly: the current month is kept even when it was created before the cutoff",
			layout: "2006-01",
			cutoff: time.Date(2024, time.March, 8, 0, 0, 0, 0, time.UTC),
			indices: []esclient.Index{
				periodicIndex("jaeger-span-2024-01", created),
				periodicIndex("jaeger-span-2024-02", time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC)),
				periodicIndex("jaeger-span-2024-03", time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC)),
				periodicIndex("jaeger-service-2024-02", created),
				periodicIndex("jaeger-dependencies-2024-02", created),
				periodicIndex("jaeger-sampling-2024-02", created),
			},
			expected: []string{
				"jaeger-span-2024-01", "jaeger-span-2024-02",
				"jaeger-service-2024-02", "jaeger-dependencies-2024-02", "jaeger-sampling-2024-02",
			},
		},
		{
			name:   "monthly: a period ending exactly at the cutoff is deleted",
			layout: "2006-01",
			cutoff: time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC),
			indices: []esclient.Index{
				periodicIndex("jaeger-span-2024-02", created),
				periodicIndex("jaeger-span-2024-03", created),
			},
			expected: []string{"jaeger-span-2024-02"},
		},
		{
			name:   "yearly",
			layout: "2006",
			cutoff: time.Date(2024, time.June, 1, 0, 0, 0, 0, time.UTC),
			indices: []esclient.Index{
				periodicIndex("jaeger-span-2023", created),
				periodicIndex("jaeger-span-2024", created),
			},
			expected: []string{"jaeger-span-2023"},
		},
		{
			name:   "daily",
			layout: "2006-01-02",
			cutoff: time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC),
			indices: []esclient.Index{
				periodicIndex("jaeger-span-2024-02-29", time.Date(2024, time.February, 29, 0, 0, 0, 0, time.UTC)),
				periodicIndex("jaeger-span-2024-03-01", created),
			},
			expected: []string{"jaeger-span-2024-02-29"},
		},
		{
			name:   "hourly",
			layout: "2006-01-02-15",
			cutoff: time.Date(2024, time.March, 1, 11, 30, 0, 0, time.UTC),
			indices: []esclient.Index{
				periodicIndex("jaeger-span-2024-03-01-10", created),
				periodicIndex("jaeger-span-2024-03-01-11", created),
			},
			expected: []string{"jaeger-span-2024-03-01-10"},
		},
		{
			name:   "monthly layout leaves daily, rollover and other indices alone",
			layout: "2006-01",
			cutoff: time.Date(2024, time.March, 8, 0, 0, 0, 0, time.UTC),
			indices: []esclient.Index{
				periodicIndex("jaeger-span-2024-01", created),
				periodicIndex("jaeger-span-2024-01-15", created),
				periodicIndex("jaeger-span-000001", created),
				periodicIndex("jaeger-span-archive", created),
				periodicIndex("jaeger-span-2024-01-old", created),
				periodicIndex("other-2024-01", created),
				periodicIndex("jaeger-span-2024-13", created),
			},
			expected: []string{"jaeger-span-2024-01"},
		},
		{
			name:   "prefix and write alias",
			layout: "2006-01",
			prefix: "v1.0+(eu)-",
			cutoff: time.Date(2024, time.March, 8, 0, 0, 0, 0, time.UTC),
			indices: []esclient.Index{
				periodicIndex("v1.0+(eu)-jaeger-span-2024-01", created),
				periodicIndex("v1.0+(eu)-jaeger-span-2024-02", created, "v1.0+(eu)-jaeger-span-write"),
				periodicIndex("jaeger-span-2024-01", created),
				periodicIndex("v1x0+(eu)-jaeger-span-2024-01", created),
			},
			expected: []string{"v1.0+(eu)-jaeger-span-2024-01"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			layout, err := ParseDateLayout(test.layout)
			require.NoError(t, err)
			filter := &IndexFilter{
				IndexPrefix:          test.prefix,
				IndexDateSeparator:   "-",
				DeleteBeforeThisDate: test.cutoff,
				DateLayout:           layout,
			}
			assert.Equal(t, test.expected, indexNames(filter.Filter(test.indices)))
		})
	}
}

// Seven days of retention on monthly indices: January, which ends on
// 1 February 00:00, is deleted only once that is seven days behind the cutoff.
func TestIndexFilterByDateLayoutWithDeletionCutoff(t *testing.T) {
	layout, err := ParseDateLayout("2006-01")
	require.NoError(t, err)
	indices := []esclient.Index{
		periodicIndex("jaeger-span-2024-01", time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)),
		periodicIndex("jaeger-span-2024-02", time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC)),
	}
	for _, test := range []struct {
		now      time.Time
		relative bool
		expected []string
	}{
		{time.Date(2024, time.January, 20, 3, 0, 0, 0, time.UTC), false, nil},
		{time.Date(2024, time.February, 6, 3, 0, 0, 0, time.UTC), false, nil},
		{time.Date(2024, time.February, 7, 3, 0, 0, 0, time.UTC), false, []string{"jaeger-span-2024-01"}},
		{time.Date(2024, time.February, 7, 23, 0, 0, 0, time.UTC), true, nil},
		{time.Date(2024, time.February, 8, 0, 0, 0, 0, time.UTC), true, []string{"jaeger-span-2024-01"}},
	} {
		filter := &IndexFilter{
			DeleteBeforeThisDate: CalculateDeletionCutoff(test.now, 7, test.relative),
			DateLayout:           layout,
		}
		assert.Equal(t, test.expected, indexNames(filter.Filter(indices)), test.now)
	}
}

// Rollover and archive indices have no date in their name, so the date layout
// does not change how they are filtered.
func TestIndexFilterDateLayoutIgnoredForRollover(t *testing.T) {
	layout, err := ParseDateLayout("2006-01")
	require.NoError(t, err)
	indices := []esclient.Index{
		periodicIndex("jaeger-span-000001", time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)),
		periodicIndex("jaeger-span-2024-01", time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)),
	}
	filter := &IndexFilter{
		Rollover:             true,
		DeleteBeforeThisDate: time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC),
		DateLayout:           layout,
	}
	assert.Equal(t, []string{"jaeger-span-000001"}, indexNames(filter.Filter(indices)))
}

// With zero days and the relative cleaner off, the plain cutoff is tomorrow
// midnight, which is the end of the current month or year on its last day.
// The period end cutoff stops at the current time, so that index is kept.
func TestIndexFilterByDateLayoutKeepsCurrentPeriodWithZeroDays(t *testing.T) {
	created := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		layout   string
		now      time.Time
		indices  []esclient.Index
		expected []string
	}{
		{
			layout:   "2006-01",
			now:      time.Date(2024, time.March, 31, 12, 0, 0, 0, time.UTC),
			indices:  []esclient.Index{periodicIndex("jaeger-span-2024-02", created), periodicIndex("jaeger-span-2024-03", created)},
			expected: []string{"jaeger-span-2024-02"},
		},
		{
			layout:   "2006",
			now:      time.Date(2024, time.December, 31, 12, 0, 0, 0, time.UTC),
			indices:  []esclient.Index{periodicIndex("jaeger-span-2023", created), periodicIndex("jaeger-span-2024", created)},
			expected: []string{"jaeger-span-2023"},
		},
	} {
		t.Run(test.layout, func(t *testing.T) {
			layout, err := ParseDateLayout(test.layout)
			require.NoError(t, err)
			for _, relative := range []bool{false, true} {
				filter := &IndexFilter{
					DeleteBeforeThisDate: CalculatePeriodEndCutoff(test.now, 0, relative),
					DateLayout:           layout,
				}
				assert.Equal(t, test.expected, indexNames(filter.Filter(test.indices)), relative)
			}
		})
	}
}
