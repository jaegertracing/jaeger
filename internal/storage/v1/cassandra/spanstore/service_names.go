// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/cache"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	casmetrics "github.com/jaegertracing/jaeger/internal/storage/cassandra/metrics"
)

const (
	insertServiceName = `INSERT INTO service_names(service_name) VALUES (?)`
	queryServiceNames = `SELECT service_name FROM service_names`
)

// ServiceNamesStorage stores known service names.
type ServiceNamesStorage struct {
	session       cassandra.Session
	writeCacheTTL time.Duration
	InsertStmt    string
	QueryStmt     string
	metrics       *casmetrics.Table
	serviceNames  cache.Cache
	logger        *zap.Logger
}

// NewServiceNamesStorage returns a new ServiceNamesStorage
func NewServiceNamesStorage(
	session cassandra.Session,
	writeCacheTTL time.Duration,
	metricsFactory metrics.Factory,
	logger *zap.Logger,
) *ServiceNamesStorage {
	return &ServiceNamesStorage{
		session:       session,
		InsertStmt:    insertServiceName,
		QueryStmt:     queryServiceNames,
		metrics:       casmetrics.NewTable(metricsFactory, "service_names"),
		writeCacheTTL: writeCacheTTL,
		logger:        logger,
		serviceNames: cache.NewLRUWithOptions(
			10000,
			&cache.Options{
				TTL:             writeCacheTTL,
				InitialCapacity: 1000,
			},
		),
	}
}

// Write saves a single service name
func (s *ServiceNamesStorage) Write(serviceName string) error {
	if isInWriteCache(serviceName, s.serviceNames, s.writeCacheTTL) {
		return nil
	}
	q := s.session.Query(s.InsertStmt).Bind(serviceName)
	if err := s.metrics.Exec(q, s.logger); err != nil {
		return err
	}
	putInWriteCache(serviceName, s.serviceNames, s.writeCacheTTL)
	return nil
}

// isInWriteCache reports whether the write cache holds the key. The cache holds a key
// for up to writeCacheTTL after its insert succeeds.
func isInWriteCache(key string, c cache.Cache, writeCacheTTL time.Duration) bool {
	return writeCacheTTL != 0 && c.Get(key) != nil
}

// putInWriteCache is called only after the insert of the key succeeds, so concurrent writers
// of a new key each insert it, which writes the same row. A key that is cached before its insert
// lets a concurrent writer skip its own insert, and when the first insert then fails, the name is
// missing from the table until a later span carries it.
func putInWriteCache(key string, c cache.Cache, writeCacheTTL time.Duration) {
	if writeCacheTTL != 0 {
		c.Put(key, key)
	}
}

// GetServices returns all services traced by Jaeger
func (s *ServiceNamesStorage) GetServices() ([]string, error) {
	iter := s.session.Query(s.QueryStmt).Iter()

	var service string
	var services []string
	for iter.Scan(&service) {
		services = append(services, service)
	}
	if err := iter.Close(); err != nil {
		err = fmt.Errorf("error reading service_names from storage: %w", err)
		return nil, err
	}
	return services, nil
}
