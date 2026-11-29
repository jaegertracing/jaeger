// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// DateLayout describes the date suffix of periodic index names, written as a
// Go time layout such as "2006-01-02" (daily), "2006-01-02-15" (hourly),
// "2006-01" (monthly) or "2006" (yearly).
type DateLayout struct {
	layout string
	// pattern matches the date suffix of an index name.
	pattern string
	// next returns the start of the period after the one starting at t.
	next func(t time.Time) time.Time
}

// ParseDateLayout validates a date layout. Only the year ("2006"), month ("01"),
// day ("02") and hour ("15") elements are accepted, joined by ASCII separators
// that are not letters or digits, and each element needs the ones above it, so
// that every name produced by the layout stands for one hour, day, month or year.
func ParseDateLayout(layout string) (*DateLayout, error) {
	var pattern strings.Builder
	seen := map[string]bool{}
	for rest := layout; rest != ""; {
		element := layoutElement(rest)
		if element != "" {
			if seen[element] {
				return nil, fmt.Errorf("date layout %q repeats %q", layout, element)
			}
			seen[element] = true
			fmt.Fprintf(&pattern, `\d{%d}`, len(element))
			rest = rest[len(element):]
			continue
		}
		c := rest[0]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 {
			return nil, fmt.Errorf("date layout %q may only contain 2006, 01, 02 and 15 joined by separators, found %q",
				layout, rest)
		}
		pattern.WriteString(regexp.QuoteMeta(rest[:1]))
		rest = rest[1:]
	}
	hasYear, hasMonth, hasDay, hasHour := seen["2006"], seen["01"], seen["02"], seen["15"]
	if !hasYear || (hasDay && !hasMonth) || (hasHour && !hasDay) {
		return nil, fmt.Errorf("date layout %q must have a year, and a month for a day and a day for an hour", layout)
	}
	if len(layout) == 6 && !strings.ContainsFunc(layout, func(r rune) bool { return r < '0' || r > '9' }) {
		// Rollover indices are numbered with six digits (jaeger-span-000001),
		// so such names could not be told apart from them.
		return nil, fmt.Errorf("date layout %q needs a separator, six digit names are used by rollover indices", layout)
	}
	d := &DateLayout{layout: layout, pattern: pattern.String()}
	switch {
	case hasHour:
		d.next = func(t time.Time) time.Time { return t.Add(time.Hour) }
	case hasDay:
		d.next = func(t time.Time) time.Time { return t.AddDate(0, 0, 1) }
	case hasMonth:
		d.next = func(t time.Time) time.Time { return t.AddDate(0, 1, 0) }
	default:
		d.next = func(t time.Time) time.Time { return t.AddDate(1, 0, 0) }
	}
	return d, nil
}

// layoutElement returns the year, month, day or hour element that s starts
// with, or "" if it starts with none of them.
func layoutElement(s string) string {
	for _, element := range []string{"2006", "01", "02", "15"} {
		if strings.HasPrefix(s, element) {
			return element
		}
	}
	return ""
}

// periodEnd returns the end of the period named by suffix, and false if
// suffix is not a valid date in this layout.
func (d *DateLayout) periodEnd(suffix string) (time.Time, bool) {
	start, err := time.ParseInLocation(d.layout, suffix, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return d.next(start), true
}
