// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package headerforwarding

import "go.opentelemetry.io/collector/featuregate"

// RejectDuplicatesGate makes the query server refuse a request that carries a
// header_forwarding header more than once. The captured value is forwarded as
// the caller's identity, and when an authenticating proxy appends its header to
// one the client already sent, keeping the first value lets the client's value
// win. Disabling the gate restores the old behavior, where the first value is
// captured and the rest are dropped, for a deployment that needs time to make
// its proxy overwrite the header.
var RejectDuplicatesGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.query.headerForwarding.rejectDuplicates",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), a query request that carries a header listed under "+
			"header_forwarding more than once is rejected with HTTP 400 or gRPC "+
			"InvalidArgument. Disable the gate to restore the old behavior, where the "+
			"first value is forwarded and the others are dropped.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/issues/10415"),
)

// rejectDuplicate reports whether the values of one configured header must fail
// the request. HTTP and gRPC both ask here, so the two transports cannot drift.
func rejectDuplicate(vals []string) bool {
	return len(vals) > 1 && RejectDuplicatesGate.IsEnabled()
}
