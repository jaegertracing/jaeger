// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// The materialize command writes the generated files of the RFC 0023 fixtures
// into the current directory. Run it with "go generate" in the fixtures package.
package main

import (
	"log"
	"os"

	"github.com/jaegertracing/jaeger/internal/servicehops/fixtures"
)

func main() {
	generated, err := fixtures.GeneratedFiles()
	if err != nil {
		log.Fatal(err)
	}
	for fileName, content := range generated {
		if err := os.WriteFile(fileName, content, 0o600); err != nil {
			log.Fatal(err)
		}
	}
}
