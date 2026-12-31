// Copyright (c) 2022 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// MustInit initializes the passed in metrics and initializes its fields using the passed in factory.
//
// It uses reflection to initialize a struct containing metrics fields
// by assigning new Counter/Gauge/Timer values with the metric name retrieved
// from the `metric` tag and stats tags retrieved from the `tags` tag.
//
// Note: all fields of the struct must be exported, have a `metric` tag, and be
// of type Counter or Gauge or Timer.
//
// Errors during Init lead to a panic.
func MustInit(metrics any, factory Factory, globalTags map[string]string) {
	if err := Init(metrics, factory, globalTags); err != nil {
		panic(err.Error())
	}
}

type metricTypes struct {
	counter   reflect.Type
	gauge     reflect.Type
	timer     reflect.Type
	histogram reflect.Type
}

// Init does the same as MustInit, but returns an error instead of
// panicking.
func Init(m any, factory Factory, globalTags map[string]string) error {
	// Allow user to opt out of reporting metrics by passing in nil.
	if factory == nil {
		factory = NullFactory
	}

	types := metricTypes{
		counter:   reflect.TypeFor[Counter](),
		gauge:     reflect.TypeFor[Gauge](),
		timer:     reflect.TypeFor[Timer](),
		histogram: reflect.TypeFor[Histogram](),
	}

	v := reflect.ValueOf(m).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		metric := field.Tag.Get("metric")
		if metric == "" {
			return fmt.Errorf("Field %s is missing a tag 'metric'", field.Name)
		}
		tags, err := parseFieldTags(field.Name, field.Tag.Get("tags"), globalTags)
		if err != nil {
			return err
		}
		timerBuckets, histogramBuckets, err := parseFieldBuckets(field, types)
		if err != nil {
			return err
		}
		obj, err := newMetricField(factory, field, metric, tags, field.Tag.Get("help"), timerBuckets, histogramBuckets, types)
		if err != nil {
			return err
		}
		v.Field(i).Set(reflect.ValueOf(obj))
	}
	return nil
}

func parseFieldTags(fieldName, tagString string, globalTags map[string]string) (map[string]string, error) {
	tags := make(map[string]string, len(globalTags))
	maps.Copy(tags, globalTags)
	if tagString == "" {
		return tags, nil
	}
	for tagPair := range strings.SplitSeq(tagString, ",") {
		tag := strings.Split(tagPair, "=")
		if len(tag) != 2 {
			return nil, fmt.Errorf(
				"Field [%s]: Tag [%s] is not of the form key=value in 'tags' string [%s]",
				fieldName, tagPair, tagString,
			)
		}
		tags[tag[0]] = tag[1]
	}
	return tags, nil
}

func parseFieldBuckets(field reflect.StructField, types metricTypes) ([]time.Duration, []float64, error) {
	bucketString := field.Tag.Get("buckets")
	if bucketString == "" {
		return nil, nil, nil
	}
	switch {
	case field.Type.AssignableTo(types.timer):
		buckets, err := parseBuckets(field.Name, bucketString, "could not be parsed as duration", time.ParseDuration)
		return buckets, nil, err
	case field.Type.AssignableTo(types.histogram):
		buckets, err := parseBuckets(field.Name, bucketString, "could not be converted to float64", func(s string) (float64, error) {
			return strconv.ParseFloat(s, 64)
		})
		return nil, buckets, err
	default:
		return nil, nil, fmt.Errorf(
			"Field [%s]: Buckets should only be defined for Timer and Histogram metric types",
			field.Name,
		)
	}
}

func parseBuckets[T any](fieldName, bucketString, reason string, parse func(string) (T, error)) ([]T, error) {
	raw := strings.Split(bucketString, ",")
	buckets := make([]T, 0, len(raw))
	for _, bucket := range raw {
		v, err := parse(bucket)
		if err != nil {
			return nil, fmt.Errorf(
				"Field [%s]: Bucket [%s] %s in 'buckets' string [%s]",
				fieldName, bucket, reason, bucketString,
			)
		}
		buckets = append(buckets, v)
	}
	return buckets, nil
}

func newMetricField(
	factory Factory,
	field reflect.StructField,
	metric string,
	tags map[string]string,
	help string,
	timerBuckets []time.Duration,
	histogramBuckets []float64,
	types metricTypes,
) (any, error) {
	switch {
	case field.Type.AssignableTo(types.counter):
		return factory.Counter(Options{
			Name: metric,
			Tags: tags,
			Help: help,
		}), nil
	case field.Type.AssignableTo(types.gauge):
		return factory.Gauge(Options{
			Name: metric,
			Tags: tags,
			Help: help,
		}), nil
	case field.Type.AssignableTo(types.timer):
		return factory.Timer(TimerOptions{
			Name:    metric,
			Tags:    tags,
			Help:    help,
			Buckets: timerBuckets,
		}), nil
	case field.Type.AssignableTo(types.histogram):
		return factory.Histogram(HistogramOptions{
			Name:    metric,
			Tags:    tags,
			Help:    help,
			Buckets: histogramBuckets,
		}), nil
	default:
		return nil, fmt.Errorf(
			"Field %s is not a pointer to timer, gauge, or counter",
			field.Name,
		)
	}
}
