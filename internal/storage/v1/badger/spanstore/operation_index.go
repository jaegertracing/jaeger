// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"cmp"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/dgraph-io/badger/v4"
	"go.opentelemetry.io/collector/featuregate"

	"github.com/jaegertracing/jaeger-idl/model/v1"
)

var operationIndexGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.badger.operationIndex",
	featuregate.StageAlpha,
	featuregate.WithRegisterDescription("Return and filter Badger operations by span kind after checking persisted index coverage."),
)

const (
	operationIndexVersion = 1
	// unknownServiceLength marks a split rebuilt from a legacy nil value. The key cannot
	// tell which service/operation split wrote those spans or which kinds they had.
	unknownServiceLength = -1
	splitHeaderSize      = 4 + 8 + 4
)

// operationSplit holds what one service/operation split wrote at an operation index key.
// The key joins service and operation with no separator, so "foo"+"barX" and "foobar"+"X"
// share a key. Each split keeps its own kinds and expiry, so both stay discoverable.
type operationSplit struct {
	serviceLength int
	// expiry is the latest Badger expiry of the spans in this split, zero meaning none.
	expiry uint64
	kinds  []string
}

func (s operationSplit) unknown() bool {
	return s.serviceLength == unknownServiceLength
}

// expired follows Badger, which treats an entry as gone once its expiry is reached.
func (s operationSplit) expired(now uint64) bool {
	return s.expiry != 0 && s.expiry <= now
}

// splitOrder sorts splits by service length, with the unknown split last.
func splitOrder(serviceLength int) int {
	if serviceLength == unknownServiceLength {
		return math.MaxInt
	}
	return serviceLength
}

func compareSplit(split operationSplit, serviceLength int) int {
	return cmp.Compare(splitOrder(split.serviceLength), splitOrder(serviceLength))
}

func encodeOperationSplits(splits []operationSplit) []byte {
	value := []byte{operationIndexVersion}
	for _, split := range splits {
		// unknownServiceLength is stored as MaxUint32, and Badger's key-size limit is smaller.
		//nolint:gosec // G115
		value = binary.BigEndian.AppendUint32(value, uint32(split.serviceLength))
		value = binary.BigEndian.AppendUint64(value, split.expiry)
		//nolint:gosec // G115
		value = binary.BigEndian.AppendUint32(value, uint32(len(split.kinds)))
		for _, kind := range split.kinds {
			// Badger's value-size limit is smaller than the uint32 length field.
			//nolint:gosec // G115
			value = binary.BigEndian.AppendUint32(value, uint32(len(kind)))
			value = append(value, kind...)
		}
	}
	return value
}

// decodeOperationSplits reads an operation index value. A legacy nil value becomes one
// unknown split that expires with the key.
func decodeOperationSplits(value []byte, keyExpiry uint64) ([]operationSplit, error) {
	if len(value) == 0 {
		return []operationSplit{{serviceLength: unknownServiceLength, expiry: keyExpiry}}, nil
	}
	if value[0] != operationIndexVersion {
		return nil, errors.New("invalid operation index version")
	}
	var splits []operationSplit
	for remaining := value[1:]; len(remaining) > 0; {
		if len(remaining) < splitHeaderSize {
			return nil, errors.New("truncated operation split")
		}
		split := operationSplit{
			serviceLength: int(binary.BigEndian.Uint32(remaining)),
			expiry:        binary.BigEndian.Uint64(remaining[4:]),
		}
		if binary.BigEndian.Uint32(remaining) == math.MaxUint32 {
			split.serviceLength = unknownServiceLength
		}
		count := binary.BigEndian.Uint32(remaining[12:])
		remaining = remaining[splitHeaderSize:]
		if len(splits) > 0 && compareSplit(splits[len(splits)-1], split.serviceLength) >= 0 {
			return nil, errors.New("operation splits must be distinct and sorted")
		}
		if split.unknown() != (count == 0) {
			return nil, errors.New("only the unknown operation split has no kinds")
		}
		for range count {
			if len(remaining) < 4 {
				return nil, errors.New("truncated operation kind length")
			}
			length := uint64(binary.BigEndian.Uint32(remaining))
			remaining = remaining[4:]
			if length > uint64(len(remaining)) {
				return nil, errors.New("truncated operation kind")
			}
			kind := string(remaining[:length])
			if len(split.kinds) > 0 && split.kinds[len(split.kinds)-1] >= kind {
				return nil, errors.New("operation kinds must be distinct and sorted")
			}
			split.kinds = append(split.kinds, kind)
			remaining = remaining[length:]
		}
		splits = append(splits, split)
	}
	if len(splits) == 0 {
		return nil, errors.New("operation index has no splits")
	}
	return splits, nil
}

// hasLiveUnknownSplit reports whether some spans at the key still have no stored kind.
func hasLiveUnknownSplit(splits []operationSplit, now uint64) bool {
	last := splits[len(splits)-1]
	return last.unknown() && !last.expired(now)
}

// operationIndexExpiry keeps the key until its last split expires.
func operationIndexExpiry(splits []operationSplit) uint64 {
	expiry := splits[0].expiry
	for _, split := range splits[1:] {
		expiry = laterExpiry(expiry, split.expiry)
	}
	return expiry
}

func nowUnix() uint64 {
	//nolint:gosec // G115
	return uint64(time.Now().Unix())
}

func spanKind(span *model.Span) string {
	for _, tag := range span.Tags {
		if tag.Key == model.SpanKindKey {
			return tag.AsString()
		}
	}
	return ""
}

// laterExpiry treats zero as the absence of expiry, as Badger does.
func laterExpiry(a, b uint64) uint64 {
	if a == 0 || b == 0 {
		return 0
	}
	return max(a, b)
}

// mergeOperationIndex adds kind to this split of the entry at key. Other splits of the same
// key keep their own kinds and expiry, and expired splits are dropped. It returns all
// splits to store and the updated split for this service.
func mergeOperationIndex(txn *badger.Txn, key []byte, serviceLength int, kind string, expiry uint64) ([]operationSplit, operationSplit, error) {
	var splits []operationSplit
	item, err := txn.Get(key)
	if err == nil {
		value, err := item.ValueCopy(nil)
		if err != nil {
			return nil, operationSplit{}, err
		}
		existing, err := decodeOperationSplits(value, item.ExpiresAt())
		if err != nil {
			// Keep the span. The old value's kinds are lost, so it becomes the unknown split.
			existing = []operationSplit{{serviceLength: unknownServiceLength, expiry: item.ExpiresAt()}}
		}
		now := nowUnix()
		for _, split := range existing {
			if !split.expired(now) {
				splits = append(splits, split)
			}
		}
	} else if !errors.Is(err, badger.ErrKeyNotFound) {
		return nil, operationSplit{}, err
	}
	index, found := slices.BinarySearchFunc(splits, serviceLength, compareSplit)
	if found {
		expiry = laterExpiry(expiry, splits[index].expiry)
	} else {
		splits = slices.Insert(splits, index, operationSplit{serviceLength: serviceLength})
	}
	split := &splits[index]
	split.expiry = expiry
	if i, found := slices.BinarySearch(split.kinds, kind); !found {
		split.kinds = slices.Insert(slices.Clone(split.kinds), i, kind)
	}
	return splits, *split, nil
}

func mergeServiceExpiry(txn *badger.Txn, key []byte, expiry uint64) (uint64, error) {
	item, err := txn.Get(key)
	if err == nil {
		return laterExpiry(expiry, item.ExpiresAt()), nil
	}
	if errors.Is(err, badger.ErrKeyNotFound) {
		return expiry, nil
	}
	return 0, err
}
