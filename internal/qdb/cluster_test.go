// This file holds the integration tests of Cluster against the live qdbd
// fixture (internal/qdbtest). They cover the breaker, the per-user cap,
// retry-once, a rejected query's session and breaker, user-pool eviction,
// the probe as the REST API's own user, and the table list. Every test that
// dials the fixture runs once per cluster, as the user the fixture names
// there, except TestAuthenticate, which checks each cluster's own verdict.
// The tests against an unreachable URI dial no fixture cluster. qdb-api-go
// pins the pool's own invariants and the error predicates upstream.
package qdb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	qdbapi "github.com/bureau14/qdb-api-go/v3"

	"github.com/bureau14/qdb-api-rest/internal/config"
	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest"
)

func init() { qdbapi.SetLogger(&qdbapi.NilLogger{}) }

// userOf returns the user a test acts as on the cluster.
func userOf(spec qdbtest.Cluster) User {
	return User{Username: spec.Username, SecretKey: spec.SecretKey}
}

// eachCluster runs the test once per cluster of the test services, as a
// subtest named by the cluster. The cluster fixture cannot serve this
// package, because it imports internal/qdb.
func eachCluster(t *testing.T, test func(t *testing.T, spec qdbtest.Cluster)) {
	t.Helper()
	for _, spec := range qdbtest.Clusters(t) {
		t.Run(spec.Name, func(t *testing.T) { test(t, spec) })
	}
}

// closeCluster drains a cluster within a bounded context. A test that
// removes tables in t.Cleanup registers closeCluster with t.Cleanup right
// after New. Cleanups run after defers and in reverse order, so the
// removals then run on the open cluster.
func closeCluster(t *testing.T, c *Cluster) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Close(ctx); err != nil {
		t.Errorf("close: %v", err)
	}
}

// anonymous names the anonymous user, which the unreachable cluster and
// the insecure cluster's login see.
var anonymous = User{}

// TestRejectedQueryReusesSession: the cluster rejects a malformed query,
// and a rejection is an answer, so the session goes back to the pool and
// the breaker counts a success.
func TestRejectedQueryReusesSession(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		c := New(spec.Config(t), nil)
		defer closeCluster(t, c)
		u := userOf(spec)

		err := c.Query(context.Background(), u, "NOT A QUERY", func(model.Batches) error { return nil })
		if err == nil {
			t.Fatal("want an error for a malformed query")
		}
		if qdbapi.IsBadSession(err) {
			t.Fatalf("a malformed query should not condemn the session: %v", err)
		}
		if s := c.poolFor(u).Stats(); s.Idle != 1 {
			t.Fatalf("rejected query did not return the session: %+v", s)
		}
		if st, n := c.breaker.state(), c.breaker.failures; st != breakerClosed || n != 0 {
			t.Fatalf("rejected query fed the breaker: state %s, failures %d", st, n)
		}
	})
}

// TestPerUserCapAndSharing: one user's concurrent calls never exceed the
// per-user cap, and two User values with the same name share one pool.
func TestPerUserCapAndSharing(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		cfg := spec.Config(t)
		cfg.Pool.PerUserMax = 2
		cfg.Pool.MaxSessions = 8
		c := New(cfg, nil)
		defer closeCluster(t, c)
		u := userOf(spec)

		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				// The cap is checked while the session is held, so the check runs
				// inside Call, because Query has already returned the session by
				// the time it answers.
				err := c.Call(context.Background(), u, func(s *Session) error {
					rec, err := s.fetch("SELECT 1")
					if rec != nil {
						rec.Release()
					}
					if st := c.poolFor(u).Stats(); st.InUse > 2 {
						t.Errorf("per-user cap exceeded: %+v", st)
					}
					return err
				})
				if err != nil {
					t.Errorf("query: %v", err)
				}
			})
		}
		wg.Wait()
		if s := c.Stats(); s.Users != 1 {
			t.Fatalf("one user should hold one pool, got %d", s.Users)
		}
	})
}

// TestBreakerOpensOnUnreachable: dialing an unreachable cluster fails,
// and after the threshold the breaker fails fast with a Retry-After.
func TestBreakerOpensOnUnreachable(t *testing.T) {
	cfg := config.Default()
	cfg.Cluster.URI = "qdb://127.0.0.1:1" // connection refused, fast
	cfg.Pool.Breaker.Failures = 2
	cfg.Pool.Breaker.OpenFor = time.Minute
	c := New(cfg, nil)
	defer closeCluster(t, c)

	ctx := context.Background()
	noop := func(*Session) error { return nil }
	for range cfg.Pool.Breaker.Failures {
		if err := c.Call(ctx, anonymous, noop); err == nil {
			t.Fatal("want a dial error against an unreachable cluster")
		}
	}
	err := c.Call(ctx, anonymous, noop)
	var open *BreakerOpenError
	if !errors.As(err, &open) {
		t.Fatalf("breaker did not open: %v", err)
	}
	if open.RetryAfter <= 0 || open.RetryAfter > time.Minute {
		t.Fatalf("Retry-After out of range: %s", open.RetryAfter)
	}
}

// TestRetryOnceOnRetryableFailure: a call that always fails retryably
// is attempted exactly twice with WithReadRetry.
func TestRetryOnceOnRetryableFailure(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		c := New(spec.Config(t), nil)
		defer closeCluster(t, c)

		attempts := 0
		err := c.Call(context.Background(), userOf(spec), func(*Session) error {
			attempts++
			return qdbapi.ErrConnectionReset // retryable
		}, WithReadRetry())
		if !errors.Is(err, qdbapi.ErrConnectionReset) {
			t.Fatalf("want the retryable error back, got %v", err)
		}
		if attempts != 2 {
			t.Fatalf("want exactly two attempts, got %d", attempts)
		}
	})
}

// TestProbeAsOwnUser: the readiness probe dials each cluster as the REST
// API's own user and runs the query. On the insecure cluster the own user
// is anonymous, because no user security file is configured.
func TestProbeAsOwnUser(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		c := New(spec.Config(t), nil)
		defer closeCluster(t, c)

		if err := c.Probe(context.Background()); err != nil {
			t.Fatalf("probe: %v", err)
		}
	})
}

// TestAuthenticate: the secure cluster accepts its user and refuses a
// wrong secret with ErrCredentialsRefused. The refusal is an answer, so
// it leaves the breaker closed and creates no pool. The anonymous user
// passes the insecure cluster.
func TestAuthenticate(t *testing.T) {
	// The test logs in twice on the secure cluster, checks what the two
	// logins left behind, and then logs in once on the insecure cluster.
	//
	//  1. The secure cluster accepts the fixture's test user.
	//  2. It refuses the same user with a wrong secret.
	//  3. Neither login left a pool behind, because Authenticate dials
	//     outside the user pools.
	//  4. The breaker stays closed with no failure counted, because a
	//     refusal is an answer from a cluster that is up.
	//  5. The insecure cluster accepts the anonymous user.
	c := New(qdbtest.Secure(t).Config(t), nil)
	defer closeCluster(t, c)

	// 1. accept the fixture user
	ctx := context.Background()
	u := userOf(qdbtest.Secure(t))
	if err := c.Authenticate(ctx, u); err != nil {
		t.Fatalf("the fixture user refused: %v", err)
	}
	// 2. refuse a wrong secret
	// The secret is base64 for "not-a-key", so it is well formed, and only
	// the cluster can reject it.
	err := c.Authenticate(ctx, User{Username: u.Username, SecretKey: "bm90LWEta2V5"})
	if !errors.Is(err, ErrCredentialsRefused) || qdbapi.IsClusterUnavailable(err) {
		t.Fatalf("want a refusal from a reachable cluster, got %v", err)
	}
	// 3. no pool left behind
	if got := c.Stats(); got.Users != 0 {
		t.Fatalf("a login left %d pool(s) behind", got.Users)
	}
	// 4. the breaker unfed
	if pos, _, failures := breakerAt(c.breaker); pos != breakerClosed || failures != 0 {
		t.Fatalf("a refused credential fed the breaker: state %s, failures %d", pos, failures)
	}

	// 5. accept the anonymous user
	i := New(qdbtest.Insecure().Config(t), nil)
	defer closeCluster(t, i)
	if err := i.Authenticate(ctx, anonymous); err != nil {
		t.Fatalf("anonymous refused by the insecure cluster: %v", err)
	}
}

// TestAuthenticateFailsFastWhenOpen: an unreachable cluster opens the
// breaker through logins too, and the next login fails at once.
func TestAuthenticateFailsFastWhenOpen(t *testing.T) {
	cfg := config.Default()
	cfg.Cluster.URI = "qdb://127.0.0.1:1"
	cfg.Pool.Breaker.Failures = 2
	cfg.Pool.Breaker.OpenFor = time.Minute
	c := New(cfg, nil)
	defer closeCluster(t, c)

	ctx := context.Background()
	for range cfg.Pool.Breaker.Failures {
		if err := c.Authenticate(ctx, anonymous); err == nil {
			t.Fatal("want a dial error against an unreachable cluster")
		}
	}
	var open *BreakerOpenError
	if err := c.Authenticate(ctx, anonymous); !errors.As(err, &open) {
		t.Fatalf("breaker did not open: %v", err)
	}
}

// fakeClock is a manually advanced clock for eviction and lifetime tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestIdleUserPoolEvicted: a user pool that has held no session for
// idle_timeout is reaped away, so the map is bounded by distinct users,
// not by logins.
func TestIdleUserPoolEvicted(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
		cfg := spec.Config(t)
		cfg.Pool.IdleTimeout = time.Minute
		cfg.Pool.MaxLifetime = time.Hour
		c := New(cfg, clk.Now)
		defer closeCluster(t, c)
		u := userOf(spec)

		if err := c.Query(context.Background(), u, "SELECT 1", func(model.Batches) error { return nil }); err != nil {
			t.Fatalf("query: %v", err)
		}
		if s := c.Stats(); s.Users != 1 {
			t.Fatalf("want one user pool after a query, got %d", s.Users)
		}

		// Past idle_timeout the pool's own reaper closes the idle session. The
		// test runs that pass itself instead of waiting for the tick.
		clk.advance(2 * time.Minute)
		up := c.poolFor(u)
		up.Reap()
		deadline := time.Now().Add(10 * time.Second)
		for s := up.Stats(); s.Idle != 0 || s.Closing != 0; s = up.Stats() {
			if time.Now().After(deadline) {
				t.Fatalf("idle session never closed: %+v", s)
			}
			time.Sleep(2 * time.Millisecond)
		}

		// One reap marks the pool empty, and the next reap past idle_timeout
		// evicts it.
		c.Reap()
		clk.advance(2 * time.Minute)
		c.Reap()
		if s := c.Stats(); s.Users != 0 {
			t.Fatalf("idle user pool was not evicted: %d users remain", s.Users)
		}
	})
}

// TestTables: a table created as the user appears in Tables on both
// clusters and is gone from it once removed.
func TestTables(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		c := New(spec.Config(t), nil)
		t.Cleanup(func() { closeCluster(t, c) })
		u := userOf(spec)
		ctx := context.Background()

		// The name is qdbtest_ plus a fresh suffix, so the qdbsh sweep that
		// internal/AGENTS.md describes under Tests finds a killed run.
		name := fmt.Sprintf("qdbtest_tables_%d", time.Now().UnixNano())
		// One double column and a remove on cleanup, so the test needs no
		// fixture, which package qdb cannot import.
		if err := c.CreateTable(ctx, u, name, time.Hour, []Column{{Name: "v", Type: "double"}}); err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = c.RemoveTable(context.Background(), u, name) })

		names, err := c.Tables(ctx, u)
		if err != nil {
			t.Fatalf("tables: %v", err)
		}
		if !slices.Contains(names, name) {
			t.Fatalf("want %s in %v", name, names)
		}
		if err := c.RemoveTable(ctx, u, name); err != nil {
			t.Fatalf("remove: %v", err)
		}
		names, err = c.Tables(ctx, u)
		if err != nil {
			t.Fatalf("tables after remove: %v", err)
		}
		if slices.Contains(names, name) {
			t.Fatalf("want %s gone from %v", name, names)
		}
	})
}

// TestTableSchemas: on both clusters, TableSchemas answers the table its
// predicate admits and fetches no metadata for the tables it rejects. The
// table was created as the user with one column of every type, and its
// schema holds $timestamp, then its columns in the binding's Arrow types,
// the symtable on its symbol column, and the shard size and TTL it was
// created with.
func TestTableSchemas(t *testing.T) {
	// The test creates, lists and compares in order.
	//
	// 1. It creates one table with every type word, a symtable on the
	//    symbol column and a one-hour shard, and two tables that the
	//    predicate rejects, all removed on cleanup.
	// 2. It lists with a predicate that admits the first table alone and
	//    drops the two rejected tables on its first call, so a lookup of a
	//    rejected name fails the listing.
	// 3. It compares the fields against a schema built here from the
	//    columns.
	// 4. It compares the shard size and the TTL.
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		c := New(spec.Config(t), nil)
		t.Cleanup(func() { closeCluster(t, c) })
		u := userOf(spec)
		ctx := context.Background()

		// 1. create the tables
		// All are named qdbtest_ for the sweep, as TestTables names its
		// table.
		name := fmt.Sprintf("qdbtest_schemas_%d", time.Now().UnixNano())
		rejected := []string{name + "_rejected_a", name + "_rejected_b"}
		for _, r := range rejected {
			if err := c.CreateTable(ctx, u, r, time.Hour, []Column{{Name: "i", Type: "int64"}}); err != nil {
				t.Fatalf("create %s: %v", r, err)
			}
			t.Cleanup(func() { _ = c.RemoveTable(context.Background(), u, r) })
		}
		symtable := name + "_sym"
		cols := []Column{
			{Name: "b", Type: "blob"},
			{Name: "d", Type: "double"},
			{Name: "i", Type: "int64"},
			{Name: "s", Type: "string"},
			{Name: "y", Type: "symbol", Symtable: symtable},
			{Name: "t", Type: "timestamp"},
		}
		if err := c.CreateTable(ctx, u, name, time.Hour, cols); err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = c.RemoveTable(context.Background(), u, name) })

		// 2. list the admitted table
		// The predicate drops both rejected tables on its first call. A
		// listing that looked up every name could look up only the first
		// listed name before that call, so it would look up at least one
		// rejected table after its drop. Not found is no retryable error,
		// so the read retry does not hide that failure.
		dropped := false
		got, err := c.TableSchemas(ctx, u, func(n string) bool {
			if !dropped {
				dropped = true
				// The default configuration lets one user hold 8
				// sessions, so the drop can lease a second session while
				// the listing holds one.
				for _, r := range rejected {
					if err := c.RemoveTable(context.Background(), u, r); err != nil {
						t.Errorf("drop %s: %v", r, err)
					}
				}
			}
			return n == name
		})
		if err != nil {
			t.Fatalf("table schemas: %v", err)
		}
		if len(got) != 1 || got[0].Name != name {
			t.Fatalf("want %s alone, got %d entries", name, len(got))
		}
		schema := got[0].Schema

		// 3. compare the fields
		// Schema.Equal compares the fields with their metadata, so the
		// symtable key is checked here. It ignores the schema's own
		// metadata, which the shard size and TTL checks below read.
		fields := []arrow.Field{{Name: "$timestamp", Type: qdbapi.TsColumnTimestamp.ArrowType()}}
		for _, col := range cols {
			f := arrow.Field{Name: col.Name, Type: columnTypes[col.Type].ArrowType(), Nullable: true}
			if col.Type == "symbol" {
				f.Metadata = arrow.NewMetadata([]string{MetaSymtable}, []string{symtable})
			}
			fields = append(fields, f)
		}
		if want := arrow.NewSchema(fields, nil); !schema.Equal(want) {
			t.Fatalf("schema:\n got %v\nwant %v", schema, want)
		}

		// 4. compare the shard size and the TTL
		// The shard is the hour in milliseconds, and the table has no TTL.
		md := schema.Metadata()
		if v, ok := md.GetValue(MetaShardSize); !ok || v != "3600000" {
			t.Fatalf("%s: got %q, %v", MetaShardSize, v, ok)
		}
		if v, ok := md.GetValue(MetaTTL); !ok || v != "0" {
			t.Fatalf("%s: got %q, %v", MetaTTL, v, ok)
		}
	})
}

// TestTableSchemasStopsWhenCancelled: on both clusters, a context that
// ends during the listing stops TableSchemas at the next name with the
// context's error, whether admit accepts or rejects that name.
func TestTableSchemasStopsWhenCancelled(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		c := New(spec.Config(t), nil)
		t.Cleanup(func() { closeCluster(t, c) })
		u := userOf(spec)

		for _, admit := range []bool{true, false} {
			t.Run(fmt.Sprintf("admit=%v", admit), func(t *testing.T) {
				name := fmt.Sprintf("qdbtest_cancel_%d", time.Now().UnixNano())
				if err := c.CreateTable(context.Background(), u, name, time.Hour, []Column{{Name: "i", Type: "int64"}}); err != nil {
					t.Fatalf("create %s: %v", name, err)
				}
				t.Cleanup(func() { _ = c.RemoveTable(context.Background(), u, name) })

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// The predicate ends the context when it reaches its table.
				// An admitted table is dropped first, so its lookup would
				// fail with not found. A rejected table may be the last
				// name, so no later lookup would notice the cancellation.
				// Either way, only the check after admit answers the
				// context's error.
				_, err := c.TableSchemas(ctx, u, func(n string) bool {
					if n != name {
						return false
					}
					cancel()
					if admit {
						if err := c.RemoveTable(context.Background(), u, n); err != nil {
							t.Errorf("drop %s: %v", n, err)
						}
					}
					return admit
				})
				// Call passes the caller's cancellation through without a
				// retry.
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("want context.Canceled, got %v", err)
				}
			})
		}
	})
}

// warmPool runs one call that makes no binding call, so the user's pool
// holds an idle session and the next call leases it without a dial.
func warmPool(t *testing.T, c *Cluster, u User) {
	t.Helper()
	if err := c.Call(context.Background(), u, func(*Session) error { return nil }); err != nil {
		t.Fatalf("warm the pool: %v", err)
	}
}

// TestCallHoldsNoProbeBeforeBindingCall checks that a closure that has made
// no C API call yet holds no probe, so the breaker stays open with its
// window over.
func TestCallHoldsNoProbeBeforeBindingCall(t *testing.T) {
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		clock := &testClock{t: time.Now()}
		c := New(spec.Config(t), clock.now)
		defer closeCluster(t, c)
		u := userOf(spec)
		warmPool(t, c, u)
		// An open breaker whose window ends now admits the next call as the
		// probe, and the streak is the one an opened breaker has.
		setBreaker(c.breaker, breakerOpen, clock.t, c.poolCfg.Breaker.Failures)

		err := c.Call(context.Background(), u, func(*Session) error {
			// The leased session is the idle one, so no dial asked the
			// breaker either.
			if pos, until, _ := breakerAt(c.breaker); pos != breakerOpen || until.After(clock.t) {
				t.Errorf("before any C API call the breaker is %s until %s, want open with its window over", pos, until)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("call: %v", err)
		}
	})
}

// TestProbeAnswerClosesBreaker checks that the probe's first C API call
// that the cluster answers closes the breaker before the closure returns.
// A lookup of a table that does not exist is an answer, so the test needs
// no table.
func TestProbeAnswerClosesBreaker(t *testing.T) {
	missing := fmt.Sprintf("qdbtest_missing_%d", time.Now().UnixNano())
	calls := []struct {
		name string
		call func(s *Session) error
	}{
		{"query", func(s *Session) error {
			// fetch returns a batch only when the query succeeds, which the
			// test does not expect, and the test releases it then.
			rec, err := s.fetch("select * from " + missing)
			if rec != nil {
				rec.Release()
			}
			return err
		}},
		{"ingest lookup", func(s *Session) error {
			_, err := s.schemaOf(missing)
			return err
		}},
	}
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		for _, tc := range calls {
			t.Run(tc.name, func(t *testing.T) {
				clock := &testClock{t: time.Now()}
				c := New(spec.Config(t), clock.now)
				defer closeCluster(t, c)
				u := userOf(spec)
				// The probe leases the idle session, so its dial cannot be
				// the call that closes the breaker.
				warmPool(t, c, u)
				setBreaker(c.breaker, breakerOpen, clock.t, c.poolCfg.Breaker.Failures)

				err := c.Call(context.Background(), u, func(s *Session) error {
					// The cluster's not-found answer is the call's error.
					_ = tc.call(s)
					if pos := c.breaker.state(); pos != breakerClosed {
						t.Errorf("after the probe's answer the breaker is %s, want closed", pos)
					}
					return nil
				})
				if err != nil {
					t.Fatalf("call: %v", err)
				}
			})
		}
	})
}

// TestOpenBreakerRefusesCalls checks that, while the window runs, the
// breaker refuses a C API call on a leased session and refuses the dial of
// a pool with no idle session.
func TestOpenBreakerRefusesCalls(t *testing.T) {
	// The statistics row goes through the path that marks the binding's
	// plain errors as an unreachable node, and the refusal must not become
	// one.
	calls := []struct {
		name string
		call func(c *Cluster, u User) error
	}{
		{"binding call", func(c *Cluster, u User) error {
			return c.Call(context.Background(), u, func(s *Session) error {
				_, err := s.tables()
				return err
			})
		}},
		{"statistics", func(c *Cluster, u User) error {
			_, err := c.Statistics(context.Background(), u)
			return err
		}},
	}
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		for _, tc := range calls {
			t.Run(tc.name, func(t *testing.T) {
				clock := &testClock{t: time.Now()}
				c := New(spec.Config(t), clock.now)
				defer closeCluster(t, c)
				u := userOf(spec)
				// The refusal then comes from the C API call and not from a
				// dial.
				warmPool(t, c, u)
				setBreaker(c.breaker, breakerOpen, clock.t.Add(time.Minute), c.poolCfg.Breaker.Failures)

				var open *BreakerOpenError
				if err := tc.call(c, u); !errors.As(err, &open) {
					t.Fatalf("want a *BreakerOpenError, got %v", err)
				}
			})
		}
		t.Run("dial", func(t *testing.T) {
			clock := &testClock{t: time.Now()}
			c := New(spec.Config(t), clock.now)
			defer closeCluster(t, c)
			u := userOf(spec)
			setBreaker(c.breaker, breakerOpen, clock.t.Add(time.Minute), c.poolCfg.Breaker.Failures)

			err := c.Call(context.Background(), u, func(*Session) error { return nil })
			var open *BreakerOpenError
			if !errors.As(err, &open) {
				t.Fatalf("want a *BreakerOpenError from the dial, got %v", err)
			}
			// No session came out of the refused dial. Dialed counts only the
			// dials that succeeded.
			if s := c.poolFor(u).Stats(); s.Idle != 0 || s.InUse != 0 || s.Dialed != 0 {
				t.Fatalf("the refused dial left sessions behind: %+v", s)
			}
		})
	})
}

// TestBudgetWaitHoldsNoProbe checks that a dial that waits for a budget
// unit has not asked the breaker yet, so a caller that leaves during the
// wait leaves the breaker open with its window over.
func TestBudgetWaitHoldsNoProbe(t *testing.T) {
	// The test needs no qdbd, because the dial never reaches a cluster.
	//
	//  1. It takes the only budget unit itself, so the pool's dial has to
	//     wait for one.
	//  2. It ends the breaker's window, so the next gated call would be
	//     the probe.
	//  3. It calls with a context that has already ended, so the dial
	//     returns the context's error from the budget wait, before the
	//     handshake.
	//  4. It checks that the breaker is still open with its window over.
	cfg := config.Default()
	// Configuration validation keeps the per-user cap within the budget.
	cfg.Pool.MaxSessions, cfg.Pool.PerUserMax = 1, 1
	clock := &testClock{t: time.Now()}
	c := New(cfg, clock.now)
	defer closeCluster(t, c)

	// 1. fill the budget
	if err := c.budget.acquire(context.Background()); err != nil {
		t.Fatalf("take the unit: %v", err)
	}
	defer c.budget.release()
	// 2. end the window
	setBreaker(c.breaker, breakerOpen, clock.t, cfg.Pool.Breaker.Failures)
	// 3. dial and leave
	// The pool reserves a dial before it looks at the context, so the
	// cancellation surfaces in the budget wait.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Call(ctx, anonymous, func(*Session) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("want the caller's cancellation from the budget wait, got %v", err)
	}
	// 4. check the breaker
	if pos, until, _ := breakerAt(c.breaker); pos != breakerOpen || until.After(clock.t) {
		t.Fatalf("after a dial that left in the budget wait the breaker is %s until %s, want open with its window over", pos, until)
	}
}

// TestReadStreamFeedsOnlyUnavailable checks that an error from the read's
// stream reaches the breaker when it says the cluster is unavailable, and
// that a client's write error does not.
func TestReadStreamFeedsOnlyUnavailable(t *testing.T) {
	// ErrConnectionReset is what a fetch inside the stream returns for a
	// lost cluster, and a plain error is what a broken pipe to the client
	// looks like.
	rows := []struct {
		name string
		err  error
		// opens says that the breaker opens after the error.
		opens bool
	}{
		{"unavailable cluster", qdbapi.ErrConnectionReset, true},
		{"client write error", errors.New("write: broken pipe"), false},
	}
	eachCluster(t, func(t *testing.T, spec qdbtest.Cluster) {
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				//  1. It creates a table under a name no other test uses.
				//  2. It reads the table with a sink that sets the streak one
				//     below the threshold and returns the row's error.
				//  3. It checks that only the unavailable cluster opened the
				//     breaker.
				c := New(spec.Config(t), nil)
				defer closeCluster(t, c)
				u := userOf(spec)
				ctx := context.Background()
				threshold := c.poolCfg.Breaker.Failures

				// 1. create the table
				name := fmt.Sprintf("qdbtest_readfeed_%d", time.Now().UnixNano())
				if err := c.CreateTable(ctx, u, name, time.Hour, []Column{{Name: "v", Type: "double"}}); err != nil {
					t.Fatalf("create: %v", err)
				}
				// The removal closes the breaker first, because the row may
				// leave it open, and runs before the cluster closes.
				defer func() {
					setBreaker(c.breaker, breakerClosed, time.Time{}, 0)
					if err := c.RemoveTable(context.Background(), u, name); err != nil {
						t.Errorf("remove %s: %v", name, err)
					}
				}()

				// 2. read with a failing sink
				// The range is one shard, because a read of an empty table
				// under no range makes the reader scan every shard of a range
				// with no end, which is slow.
				o := ReadOptions{BatchSize: 16, Start: time.Unix(0, 0), End: time.Unix(3600, 0)}
				err := c.Read(ctx, u, name, o, func(model.Batches) error {
					// The open and the column lookup fed successes that reset
					// the streak, so the sink sets it again.
					setBreaker(c.breaker, breakerClosed, time.Time{}, threshold-1)
					return row.err
				})
				if !errors.Is(err, row.err) {
					t.Fatalf("want the sink's error, got %v", err)
				}

				// 3. check the breaker
				pos, _, failures := breakerAt(c.breaker)
				if row.opens && pos != breakerOpen {
					t.Fatalf("after an unavailable cluster in the stream the breaker is %s, want open", pos)
				}
				if !row.opens && (pos != breakerClosed || failures != threshold-1) {
					t.Fatalf("after a write error the breaker is %s with %d failures, want closed with %d", pos, failures, threshold-1)
				}
			})
		}
	})
}
