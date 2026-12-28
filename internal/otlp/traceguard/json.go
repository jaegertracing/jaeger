// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"

	jsoniter "github.com/json-iterator/go"
)

// errMalformedJSON is the root of every JSON syntax error. Error messages never
// include decoded values, so a rejected request is not echoed back to the
// client.
var errMalformedJSON = errors.New("malformed OTLP JSON payload")

func validateJSON(data []byte, limits limits) error {
	walker := &jsonWalker{
		iter:   jsoniter.ParseBytes(jsoniter.ConfigFastest, data),
		budget: budget{limits: limits},
	}
	return walker.walkMessage(messageExportRequest, 1)
}

// jsonWalker reads a request with the parser that pdata uses, in the order in
// which pdata reads it, and stops at the first error. pdata therefore decodes a
// request that passes without an error, into the elements that were counted.
//
// No other parser gives that guarantee, because pdata does not stop at an
// error. It goes on to build elements from whatever follows, which can be the
// text of a string. It also takes an empty field name for the end of the
// object, and builds more elements of the parent from the value of that field.
type jsonWalker struct {
	iter   *jsoniter.Iterator
	budget budget
	// field is the last field defined by OTLP that was read.
	field string
	// buffer is reused by every value that is decoded.
	buffer []byte
}

// walkMessage reads one message. pdata accepts null for a message, including an
// element of a repeated field, which it has already allocated by then.
func (w *jsonWalker) walkMessage(kind messageKind, depth int) error {
	if err := w.budget.consumeMessage(kind, depth); err != nil {
		return err
	}

	var seen uint64 // the fields that this message has had
	for name := w.iter.ReadObject(); name != "" && w.iter.Error == nil; name = w.iter.ReadObject() {
		field, known := fieldsByName[kind][name]
		// pdata allocates the name of an unknown field and of each further
		// occurrence of a field, even when it holds an empty array.
		if !known || seen&field.bit != 0 {
			if err := w.budget.consumeElement(); err != nil {
				return err
			}
		}
		if !known {
			w.iter.Skip()
			continue
		}
		seen |= field.bit
		w.field = name
		if err := w.walkField(kind, field, depth); err != nil {
			return err
		}
	}
	return w.malformed()
}

// walkField reads the value of a field, or every element of a repeated one.
func (w *jsonWalker) walkField(parent messageKind, field *otlpField, depth int) error {
	if !field.repeated {
		return w.walkValue(parent, field, depth)
	}
	for w.iter.ReadArray() {
		if err := w.budget.consumeElement(); err != nil {
			return err
		}
		if err := w.walkValue(parent, field, depth); err != nil {
			return err
		}
	}
	return w.malformed()
}

func (w *jsonWalker) walkValue(parent messageKind, field *otlpField, depth int) error {
	if field.child != notMessage {
		return w.walkMessage(field.child, childDepth(parent, field.child, depth))
	}
	field.json(w)
	return w.malformed()
}

// malformed returns an error if the parser has failed. The error leaves out the
// parser's message, which quotes the request.
func (w *jsonWalker) malformed() error {
	switch {
	case w.iter.Error == nil:
		return nil
	case w.field == "":
		return errMalformedJSON
	default:
		return fmt.Errorf("%w near field %q", errMalformedJSON, w.field)
	}
}

// jsonScalar reads a value by the rule that pdata has for one scalar type, and
// fails the parser if pdata would.
type jsonScalar func(w *jsonWalker)

// readJSONString does not copy a string that has no escapes. pdata's own rule
// copies every string.
func readJSONString(w *jsonWalker) {
	switch w.iter.WhatIsNext() {
	case jsoniter.StringValue, jsoniter.NilValue:
		w.iter.Skip()
	default:
		w.fail()
	}
}

func readJSONBool(w *jsonWalker) {
	w.iter.ReadBool()
}

func readJSONInt32(w *jsonWalker) {
	readJSONNumber(w, w.iter.ReadInt32, decimal(strconv.ParseInt, 32))
}

func readJSONInt64(w *jsonWalker) {
	readJSONNumber(w, w.iter.ReadInt64, decimal(strconv.ParseInt, 64))
}

func readJSONUint32(w *jsonWalker) {
	readJSONNumber(w, w.iter.ReadUint32, decimal(strconv.ParseUint, 32))
}

func readJSONUint64(w *jsonWalker) {
	readJSONNumber(w, w.iter.ReadUint64, decimal(strconv.ParseUint, 64))
}

func readJSONDouble(w *jsonWalker) {
	readJSONNumber(w, w.iter.ReadFloat64, func(text string) bool {
		_, err := strconv.ParseFloat(text, 64)
		return err == nil
	})
}

func readJSONEnum(values map[string]int32) jsonScalar {
	return func(w *jsonWalker) {
		readJSONNumber(w, w.iter.ReadInt32, func(text string) bool {
			_, ok := values[text]
			return ok
		})
	}
}

func readJSONBytes(w *jsonWalker) {
	var err error
	w.buffer, err = base64.StdEncoding.AppendDecode(w.buffer[:0], w.iter.ReadStringAsSlice())
	if err != nil {
		w.fail()
	}
}

func readJSONID(size int) jsonScalar {
	return func(w *jsonWalker) {
		text := w.iter.ReadStringAsSlice()
		if len(text) == 0 {
			return
		}
		if len(text) != hex.EncodedLen(size) {
			w.fail()
			return
		}
		var err error
		w.buffer, err = hex.AppendDecode(w.buffer[:0], text)
		if err != nil {
			w.fail()
		}
	}
}

// readJSONNumber reads a number, or a string that validText accepts.
func readJSONNumber[T any](w *jsonWalker, read func() T, validText func(string) bool) {
	switch w.iter.WhatIsNext() {
	case jsoniter.NumberValue:
		read()
	case jsoniter.StringValue:
		if !validText(w.iter.ReadString()) {
			w.fail()
		}
	default:
		w.fail()
	}
}

func decimal[T any](parse func(text string, base, bitSize int) (T, error), bitSize int) func(string) bool {
	return func(text string) bool {
		_, err := parse(text, 10, bitSize)
		return err == nil
	}
}

func (w *jsonWalker) fail() {
	w.iter.ReportError("traceguard", "invalid value")
}
