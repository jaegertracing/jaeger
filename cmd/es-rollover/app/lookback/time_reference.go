// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package lookback

import (
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/collector/featuregate"
)

var relativeTimeLookbackGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.es.rollover.relativeTimeLookback",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), lookback with --unit days, weeks, months or years removes "+
			"an index from the read alias only when it was created more than UNIT_COUNT units "+
			"before the current time. Disable the gate to restore the old cutoff, which counted "+
			"back from tomorrow midnight for days and weeks, and from today midnight for months "+
			"and years.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/issues/10431"),
)

// validUnits are the only values getTimeReference accepts for the --unit flag.
var validUnits = []string{"seconds", "minutes", "hours", "days", "weeks", "months", "years"}

func getTimeReference(currentTime time.Time, units string, unitCount int) (time.Time, error) {
	switch units {
	case "seconds":
		return currentTime.Truncate(time.Second).Add(-time.Duration(unitCount) * time.Second), nil
	case "minutes":
		return currentTime.Truncate(time.Minute).Add(-time.Duration(unitCount) * time.Minute), nil
	case "hours":
		return currentTime.Truncate(time.Hour).Add(-time.Duration(unitCount) * time.Hour), nil
	case "days":
		if relativeTimeLookbackGate.IsEnabled() {
			return currentTime.Add(-time.Hour * 24 * time.Duration(unitCount)), nil
		}
		year, month, day := currentTime.Date()
		tomorrowMidnight := time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(0, 0, 1)
		return tomorrowMidnight.Add(-time.Hour * 24 * time.Duration(unitCount)), nil
	case "weeks":
		if relativeTimeLookbackGate.IsEnabled() {
			return currentTime.Add(-time.Hour * 24 * time.Duration(7*unitCount)), nil
		}
		year, month, day := currentTime.Date()
		tomorrowMidnight := time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(0, 0, 1)
		return tomorrowMidnight.Add(-time.Hour * 24 * time.Duration(7*unitCount)), nil
	case "months":
		if relativeTimeLookbackGate.IsEnabled() {
			return currentTime.AddDate(0, -1*unitCount, 0), nil
		}
		year, month, day := currentTime.Date()
		return time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(0, -1*unitCount, 0), nil
	case "years":
		if relativeTimeLookbackGate.IsEnabled() {
			return currentTime.AddDate(-1*unitCount, 0, 0), nil
		}
		year, month, day := currentTime.Date()
		return time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location()).AddDate(-1*unitCount, 0, 0), nil
	default:
		return time.Time{}, fmt.Errorf("unknown unit %q, expected one of: %s", units, strings.Join(validUnits, ", "))
	}
}
