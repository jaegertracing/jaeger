// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The names are constants of the package, and each must be in derivations.json
// with the output shape of the function that takes it.
func TestDerivationByName(t *testing.T) {
	outputByName := map[DerivationName]OutputShape{
		GraphByService:             OutputGraph,
		GraphByEndpoint:            OutputGraph,
		GraphByServiceAndInstance:  OutputGraph,
		GraphByEndpointAndInstance: OutputGraph,
		PathsByEndpoint:            OutputPaths,
		LinksByService:             OutputLinks,
	}
	for name, output := range outputByName {
		assert.Equal(t, output, DerivationByName(name).Output, string(name))
	}
	// The file holds these and the nodes derivation, which needs no name in code.
	assert.Len(t, Derivations(), len(outputByName)+1)
}

func TestDerivationByName_UnknownName(t *testing.T) {
	assert.PanicsWithValue(t, `servicehops: no derivation "no-such"`, func() {
		DerivationByName("no-such")
	})
}

func TestParseDerivations_Errors(t *testing.T) {
	tests := []struct {
		name     string
		fileJSON string
		errorMsg string
	}{
		{
			name:     "malformed JSON",
			fileJSON: `{`,
			errorMsg: "derivations.json: unexpected end of JSON input",
		},
		{
			name:     "unknown key field",
			fileJSON: `{"derivations": [{"name": "links", "key": ["host"], "output": "links"}]}`,
			errorMsg: `derivations.json: links has unknown key field "host"`,
		},
		{
			name:     "unknown output",
			fileJSON: `{"derivations": [{"name": "links", "key": ["service"], "output": "edges"}]}`,
			errorMsg: `derivations.json: links has unknown output "edges"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseDerivations([]byte(test.fileJSON))
			require.EqualError(t, err, test.errorMsg)
			assert.Panics(t, func() { mustParseDerivations([]byte(test.fileJSON)) })
		})
	}
}

// A caller that changes a derivation it was given must not change the
// derivations of the package.
func TestDerivations_ReturnCopies(t *testing.T) {
	DerivationByName(GraphByEndpoint).Key[1] = KeyFieldInstance
	Derivations()[0].Name = "changed"
	for _, derivation := range Derivations() {
		if derivation.Name == GraphByEndpoint {
			derivation.Key[0] = KeyFieldInstance
		}
	}
	assert.Equal(t, []KeyField{KeyFieldService, KeyFieldEndpoint}, DerivationByName(GraphByEndpoint).Key)
	assert.Equal(t, DerivationName("nodes"), Derivations()[0].Name)
}
