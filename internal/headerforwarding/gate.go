// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package headerforwarding

import "go.opentelemetry.io/collector/featuregate"

// forwardAllValuesGate exists because released versions forward only the first
// value of a header_forwarding header that a request carries more than once,
// and a deployment may depend on that. With the gate disabled, only the first
// value is captured.
var forwardAllValuesGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.query.headerForwarding.forwardAllValues",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), a query request that carries a header listed under "+
			"header_forwarding more than once is forwarded with every value of that header, "+
			"in the order received. Disable the gate to forward only the first value of a "+
			"repeated header and drop the others.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/issues/10415"),
)

// capturedValues returns the values to forward for one configured header.
// HTTP and gRPC capture both call it, so that the gate is checked in one place.
func capturedValues(vals []string) []string {
	if len(vals) > 1 && !forwardAllValuesGate.IsEnabled() {
		return vals[:1]
	}
	return vals
}
