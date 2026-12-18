// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package frontend

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/examples/hotrod/pkg/log"
	"github.com/jaegertracing/jaeger/examples/hotrod/pkg/pool"
	"github.com/jaegertracing/jaeger/examples/hotrod/services/customer"
	"github.com/jaegertracing/jaeger/examples/hotrod/services/driver"
	"github.com/jaegertracing/jaeger/examples/hotrod/services/route"
)

type (
	fakeCustomer struct {
		cust *customer.Customer
		err  error
	}

	fakeDriver struct {
		drivers []driver.Driver
		err     error
	}

	fakeRoute struct {
		find func(pickup, dropoff string) (*route.Route, error)
	}
)

func (f fakeCustomer) Get(_ context.Context, _ int) (*customer.Customer, error) {
	return f.cust, f.err
}

func (f fakeDriver) FindNearest(_ context.Context, _ string) ([]driver.Driver, error) {
	return f.drivers, f.err
}

func (f fakeRoute) FindRoute(_ context.Context, pickup, dropoff string) (*route.Route, error) {
	return f.find(pickup, dropoff)
}

func TestBestETAGet(t *testing.T) {
	testCustomer := &customer.Customer{ID: "123", Name: "Acme", Location: "100,200"}
	customerErr := errors.New("customer lookup failed")
	driverErr := errors.New("driver lookup failed")
	routeErr := errors.New("route lookup failed")

	t.Run("returns route error", func(t *testing.T) {
		p := pool.New(2)
		defer p.Stop()

		eta := &bestETA{
			customer: fakeCustomer{cust: testCustomer},
			driver: fakeDriver{drivers: []driver.Driver{
				{DriverID: "D1", Location: "1,1"},
				{DriverID: "D2", Location: "2,2"},
			}},
			route: fakeRoute{find: func(pickup, _ string) (*route.Route, error) {
				if pickup == "2,2" {
					return nil, routeErr
				}
				return &route.Route{ETA: 5 * time.Minute}, nil
			}},
			pool:   p,
			logger: log.NewFactory(zap.NewNop()),
		}

		resp, err := eta.Get(t.Context(), 123)
		require.ErrorIs(t, err, routeErr)
		assert.Nil(t, resp)
	})

	t.Run("selects driver with shortest ETA", func(t *testing.T) {
		p := pool.New(2)
		defer p.Stop()

		eta := &bestETA{
			customer: fakeCustomer{cust: testCustomer},
			driver: fakeDriver{drivers: []driver.Driver{
				{DriverID: "D1", Location: "1,1"},
				{DriverID: "D2", Location: "2,2"},
			}},
			route: fakeRoute{find: func(pickup, _ string) (*route.Route, error) {
				if pickup == "1,1" {
					return &route.Route{ETA: 10 * time.Minute}, nil
				}
				return &route.Route{ETA: 3 * time.Minute}, nil
			}},
			pool:   p,
			logger: log.NewFactory(zap.NewNop()),
		}

		resp, err := eta.Get(t.Context(), 123)
		require.NoError(t, err)
		assert.Equal(t, &Response{Driver: "D2", ETA: 3 * time.Minute}, resp)
	})

	t.Run("returns error when no routes found", func(t *testing.T) {
		p := pool.New(1)
		defer p.Stop()

		eta := &bestETA{
			customer: fakeCustomer{cust: testCustomer},
			driver:   fakeDriver{},
			route:    fakeRoute{},
			pool:     p,
			logger:   log.NewFactory(zap.NewNop()),
		}

		resp, err := eta.Get(t.Context(), 123)
		require.EqualError(t, err, "no routes found")
		assert.Nil(t, resp)
	})

	t.Run("returns customer error", func(t *testing.T) {
		eta := &bestETA{
			customer: fakeCustomer{err: customerErr},
			logger:   log.NewFactory(zap.NewNop()),
		}

		resp, err := eta.Get(t.Context(), 123)
		require.ErrorIs(t, err, customerErr)
		assert.Nil(t, resp)
	})

	t.Run("returns driver error", func(t *testing.T) {
		eta := &bestETA{
			customer: fakeCustomer{cust: testCustomer},
			driver:   fakeDriver{err: driverErr},
			logger:   log.NewFactory(zap.NewNop()),
		}

		resp, err := eta.Get(t.Context(), 123)
		require.ErrorIs(t, err, driverErr)
		assert.Nil(t, resp)
	})
}
