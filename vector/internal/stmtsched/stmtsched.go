// Package stmtsched runs concurrent database/sql clients one SQL statement at
// a time and explores every order of their statements.
//
// Each client is an actor: a goroutine whose context names it. A database
// opened with OpenDB stops an actor before each query, exec and commit, and
// the scheduler releases one stopped actor at a time. Explore repeats a
// scenario once per order, so a test sees every interleaving of the actors'
// statements against a real database. Statements run without an actor in
// their context, such as fixture setup, pass straight through.
//
// A statement is the unit of interleaving because each one sees the
// database's committed state when it runs (PostgreSQL READ COMMITTED,
// SQLite autocommit). A commit is a step too, because a transaction's writes
// become visible to others only then. The scheduler waits for a released
// actor to reach its next statement or finish, so an actor must not block
// inside the database on another actor's lock; Explore fails after a timeout
// when one does.
package stmtsched

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Step is one statement an actor was released to run.
type Step struct {
	Actor string
	// Kind is "query", "exec" or "commit".
	Kind string
	SQL  string
}

// Run is one execution of a scenario under one order of statements.
type Run struct {
	choices []int
	trace   []decision
	// ctx is the actors' context. Wait cancels it to abort the run, which
	// fails their statements and rolls back their transactions.
	ctx    context.Context //nolint:containedctx // Actors outlive no call; the run owns their lifetime.
	cancel context.CancelFunc

	mu      sync.Mutex
	changed *sync.Cond
	actors  map[string]*actor
	steps   []Step
	aborted bool
	// OnStep, when set, is called after each released step finishes and
	// before the next one is released, while no actor is running. It may
	// read the database through a handle without an actor.
	OnStep func(Step)
	// Gate, when set, reports which statements stop at the scheduler. Any
	// other statement runs as part of the actor's previous step. Leave out
	// only statements that cannot change what another actor's statements
	// see, nor see what another actor's statements change; otherwise the
	// search misses orders.
	Gate func(Step) bool
}

type decision struct {
	options []string
	chosen  int
}

type actor struct {
	name    string
	parked  *Step
	release chan struct{}
	done    bool
	err     error
}

type actorKey struct{}

type actorRef struct {
	run  *Run
	name string
}

// Go starts an actor. Its statements run only when the scheduler releases
// them, which begins in Wait.
func (r *Run) Go(name string, fn func(ctx context.Context) error) {
	r.mu.Lock()
	if _, ok := r.actors[name]; ok {
		r.mu.Unlock()
		panic("stmtsched: duplicate actor " + name)
	}
	a := &actor{name: name, release: make(chan struct{})}
	r.actors[name] = a
	r.mu.Unlock()
	ctx := context.WithValue(r.ctx, actorKey{}, actorRef{run: r, name: name})
	go func() {
		err := fn(ctx)
		r.mu.Lock()
		a.done, a.err = true, err
		r.changed.Broadcast()
		r.mu.Unlock()
	}()
}

// Wait runs the actors to completion in this run's order and returns their
// errors by actor name. It returns an error when an actor stays inside the
// database longer than timeout, or when the run diverged from an earlier run
// with the same order, which means the scenario is not deterministic. On an
// error it aborts the run first: it cancels the actors' context, releases
// every parked actor, and waits up to timeout for them to finish, so no
// actor is left holding a transaction open.
func (r *Run) Wait(timeout time.Duration) (map[string]error, error) {
	for {
		r.mu.Lock()
		if err := r.settle(timeout); err != nil {
			err = r.abort(err, timeout)
			r.mu.Unlock()
			return nil, err
		}
		var parked []string
		for name, a := range r.actors {
			if a.parked != nil {
				parked = append(parked, name)
			}
		}
		if len(parked) == 0 {
			errs := make(map[string]error, len(r.actors))
			for name, a := range r.actors {
				errs[name] = a.err
			}
			r.mu.Unlock()
			return errs, nil
		}
		slices.Sort(parked)
		chosen := 0
		depth := len(r.trace)
		if depth < len(r.choices) {
			chosen = r.choices[depth]
			if chosen >= len(parked) {
				err := r.abort(fmt.Errorf("stmtsched: run diverged at step %d: %d actors waiting, replay chose %d", depth, len(parked), chosen), timeout)
				r.mu.Unlock()
				return nil, err
			}
		}
		r.trace = append(r.trace, decision{options: parked, chosen: chosen})
		a, ok := r.actors[parked[chosen]]
		if !ok || a == nil || a.parked == nil {
			err := r.abort(fmt.Errorf("stmtsched: parked actor %q is unavailable", parked[chosen]), timeout)
			r.mu.Unlock()
			return nil, err
		}
		step := *a.parked
		a.parked = nil
		r.steps = append(r.steps, step)
		close(a.release)
		a.release = make(chan struct{})
		// Wait for the released statement to finish before observing.
		if err := r.settle(timeout); err != nil {
			err = r.abort(err, timeout)
			r.mu.Unlock()
			return nil, err
		}
		onStep := r.OnStep
		r.mu.Unlock()
		if onStep != nil {
			onStep(step)
		}
	}
}

// settle waits, holding r.mu, until every actor is parked or done.
func (r *Run) settle(timeout time.Duration) error {
	running := r.waitFor(timeout, func(a *actor) bool { return a.done || a.parked != nil })
	if len(running) == 0 {
		return nil
	}
	return fmt.Errorf("stmtsched: %s still running after %s; an actor may be waiting on another's lock", strings.Join(running, ", "), timeout)
}

// abort ends the run after err, holding r.mu: it cancels the actors'
// context, releases every parked actor, and stops parking, so each actor's
// statements fail and its transactions roll back. It waits up to timeout
// for every actor to finish.
func (r *Run) abort(err error, timeout time.Duration) error {
	r.aborted = true
	r.cancel()
	for _, a := range r.actors {
		if a.parked != nil {
			a.parked = nil
			close(a.release)
			a.release = make(chan struct{})
		}
	}
	if running := r.waitFor(timeout, func(a *actor) bool { return a.done }); len(running) > 0 {
		return fmt.Errorf("%w; %s did not stop within %s of the abort", err, strings.Join(running, ", "), timeout)
	}
	return err
}

// waitFor waits, holding r.mu, up to timeout until ready holds for every
// actor, and returns the sorted names of those it does not hold for.
func (r *Run) waitFor(timeout time.Duration, ready func(*actor) bool) []string {
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() {
		r.mu.Lock()
		r.changed.Broadcast()
		r.mu.Unlock()
	})
	defer timer.Stop()
	for {
		var waiting []string
		for name, a := range r.actors {
			if !ready(a) {
				waiting = append(waiting, name)
			}
		}
		if len(waiting) == 0 || !time.Now().Before(deadline) {
			slices.Sort(waiting)
			return waiting
		}
		r.changed.Wait()
	}
}

// Steps returns the statements in the order they ran.
func (r *Run) Steps() []Step {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.steps)
}

// Order describes this run's order of actors, one name per step.
func (r *Run) Order() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, len(r.steps))
	for i, s := range r.steps {
		names[i] = s.Actor
	}
	return strings.Join(names, " ")
}

// park stops the actor in ctx before step until the scheduler releases it.
// A context without an actor passes through.
func park(ctx context.Context, kind, query string) {
	ref, ok := ctx.Value(actorKey{}).(actorRef)
	if !ok {
		return
	}
	ref.run.park(ref.name, kind, query)
}

func (r *Run) park(name, kind, query string) {
	step := Step{Actor: name, Kind: kind, SQL: query}
	if r.Gate != nil && !r.Gate(step) {
		return
	}
	r.mu.Lock()
	if r.aborted {
		// The context is canceled, so the statement fails at once.
		r.mu.Unlock()
		return
	}
	a, ok := r.actors[name]
	if !ok || a == nil {
		r.mu.Unlock()
		return
	}
	a.parked = &step
	release := a.release
	r.changed.Broadcast()
	r.mu.Unlock()
	<-release
}

// newRun starts a run that replays choices, under a context its actors
// inherit until the run is canceled.
func newRun(ctx context.Context, choices []int) *Run {
	run := &Run{choices: choices, actors: map[string]*actor{}}
	run.changed = sync.NewCond(&run.mu)
	run.ctx, run.cancel = context.WithCancel(ctx)
	return run
}

// Explore calls scenario once for every order of the actors' statements,
// and returns the number of runs. scenario starts actors on the run, calls
// Wait, and checks the outcome; it must build fresh database state each
// time so every run starts alike. maxRuns bounds the search; Explore fails
// the test when it is reached.
func Explore(tb testing.TB, maxRuns int, scenario func(run *Run)) int {
	tb.Helper()
	var choices []int
	for runs := 1; ; runs++ {
		run := newRun(tb.Context(), choices)
		scenario(run)
		run.cancel()
		if tb.Failed() {
			tb.Logf("stmtsched: failing order: %s", run.Order())
			return runs
		}
		next, ok := nextChoices(run.trace)
		if !ok {
			return runs
		}
		if runs >= maxRuns {
			require.FailNowf(tb, "stmtsched: too many orders", "more than %d; raise maxRuns or shrink the scenario", maxRuns)
		}
		choices = next
	}
}

// nextChoices returns the order after trace in depth-first order: the
// deepest decision that has an untried option takes it, and later
// decisions start over at their first option.
func nextChoices(trace []decision) ([]int, bool) {
	for i := len(trace) - 1; i >= 0; i-- {
		if trace[i].chosen+1 < len(trace[i].options) {
			next := make([]int, i+1)
			for j := range i {
				next[j] = trace[j].chosen
			}
			next[i] = trace[i].chosen + 1
			return next, true
		}
	}
	return nil, false
}

// OpenDB returns a handle on the database db reaches through dsn whose
// statements stop at the scheduler when their context names an actor.
func OpenDB(db *sql.DB, dsn string) (*sql.DB, error) {
	inner := db.Driver()
	var connector driver.Connector
	if dc, ok := inner.(driver.DriverContext); ok {
		c, err := dc.OpenConnector(dsn)
		if err != nil {
			return nil, err
		}
		connector = c
	} else {
		connector = dsnConnector{driver: inner, dsn: dsn}
	}
	return sql.OpenDB(gatedConnector{inner: connector}), nil
}

type dsnConnector struct {
	driver driver.Driver
	dsn    string
}

func (c dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.driver.Open(c.dsn) }
func (c dsnConnector) Driver() driver.Driver                        { return c.driver }

type gatedConnector struct{ inner driver.Connector }

func (c gatedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &gatedConn{inner: conn}, nil
}

func (c gatedConnector) Driver() driver.Driver { return c.inner.Driver() }

type gatedConn struct{ inner driver.Conn }

func (c *gatedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *gatedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var stmt driver.Stmt
	var err error
	if p, ok := c.inner.(driver.ConnPrepareContext); ok {
		stmt, err = p.PrepareContext(ctx, query)
	} else {
		stmt, err = c.inner.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &gatedStmt{inner: stmt, query: query}, nil
}

func (c *gatedConn) Close() error { return c.inner.Close() }

func (c *gatedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *gatedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	var tx driver.Tx
	var err error
	if b, ok := c.inner.(driver.ConnBeginTx); ok {
		tx, err = b.BeginTx(ctx, opts)
	} else {
		tx, err = c.inner.Begin() //nolint:staticcheck // Fallback for drivers without BeginTx.
	}
	if err != nil {
		return nil, err
	}
	return gatedTx{inner: tx, ctx: ctx}, nil
}

func (c *gatedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	park(ctx, "query", query)
	return q.QueryContext(ctx, query, args)
}

func (c *gatedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.inner.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	park(ctx, "exec", query)
	return e.ExecContext(ctx, query, args)
}

func (c *gatedConn) CheckNamedValue(v *driver.NamedValue) error {
	if checker, ok := c.inner.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(v)
	}
	return driver.ErrSkip
}

func (c *gatedConn) ResetSession(ctx context.Context) error {
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *gatedConn) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type gatedStmt struct {
	inner driver.Stmt
	query string
}

func (s *gatedStmt) Close() error  { return s.inner.Close() }
func (s *gatedStmt) NumInput() int { return s.inner.NumInput() }

func (s *gatedStmt) Exec(args []driver.Value) (driver.Result, error) {
	return nil, errors.New("stmtsched: Exec without a context is not supported")
}

func (s *gatedStmt) Query(args []driver.Value) (driver.Rows, error) {
	return nil, errors.New("stmtsched: Query without a context is not supported")
}

func (s *gatedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	e, ok := s.inner.(driver.StmtExecContext)
	if !ok {
		return nil, errors.New("stmtsched: driver statement lacks ExecContext")
	}
	park(ctx, "exec", s.query)
	return e.ExecContext(ctx, args)
}

func (s *gatedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := s.inner.(driver.StmtQueryContext)
	if !ok {
		return nil, errors.New("stmtsched: driver statement lacks QueryContext")
	}
	park(ctx, "query", s.query)
	return q.QueryContext(ctx, args)
}

func (s *gatedStmt) CheckNamedValue(v *driver.NamedValue) error {
	if checker, ok := s.inner.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(v)
	}
	return driver.ErrSkip
}

type gatedTx struct {
	inner driver.Tx
	ctx   context.Context //nolint:containedctx // Commit has no context; the transaction's names its actor.
}

// Commit commits unless the run was aborted while it was parked. By then
// database/sql has marked the transaction done, so its own rollback on
// cancellation does nothing, and a driver that commits without a context,
// such as mattn's, would commit the aborted actor's writes.
func (t gatedTx) Commit() error {
	park(t.ctx, "commit", "COMMIT")
	if err := t.ctx.Err(); err != nil {
		return errors.Join(err, t.inner.Rollback())
	}
	return t.inner.Commit()
}

func (t gatedTx) Rollback() error { return t.inner.Rollback() }
