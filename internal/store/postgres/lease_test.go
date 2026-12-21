// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestAFailedRenewalIsTriedAgain: a renewal the database fails, here a
// server that closes every connection, ends neither the renewing nor the
// lease: the next tick renews again, until the lease is released or lost.
func TestAFailedRenewalIsTriedAgain(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tried := make(chan struct{}, 64)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
			select {
			case tried <- struct{}{}:
			default:
			}
		}
	}()
	pool, err := pgxpool.New(t.Context(), "postgres://u@"+ln.Addr().String()+"/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{pool: pool, ttl: 40 * time.Millisecond, log: slog.New(slog.DiscardHandler)}
	l := &lease{s: s, id: "sess_a", gen: 1, lost: make(chan struct{}), stop: make(chan struct{})}
	stopped := make(chan struct{})
	go func() {
		l.keep(context.WithoutCancel(t.Context()), l.stop)
		close(stopped)
	}()
	for n := range 3 {
		select {
		case <-tried:
		case <-stopped:
			t.Fatalf("the renewing stopped after %d failed renewals of a lease nobody took", n)
		case <-time.After(10 * time.Second):
			t.Fatalf("no renewal after %d failed ones", n)
		}
	}
	select {
	case <-l.Lost():
		t.Fatal("a failed renewal lost the lease")
	default:
	}
	l.end()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the renewing outlived the lease")
	}
	pool.Close()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}
