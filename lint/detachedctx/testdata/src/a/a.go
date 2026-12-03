package a

import (
	c "context"
	"crypto/tls"
	"database/sql"
	"net"
	"net/http"
	"time"
)

type dbAlias = sql.DB
type fake[T any] struct{}

func (fake[T]) PingContext(c.Context) {}

func read[T any](ctx c.Context, db *dbAlias, key T) {
	detach := c.WithoutCancel
	free := detach(ctx)
	copy := free
	ping := db.PingContext
	_ = ping(copy) // want "give it its own deadline with context.WithTimeout"
	child, stop := c.WithCancel(free)
	defer stop()
	_, _ = db.ExecContext(child, "SELECT 1")                      // want "give it its own deadline with context.WithTimeout"
	_ = (*dbAlias).PingContext(db, c.WithValue(copy, "key", key)) // want "give it its own deadline with context.WithTimeout"
}

func network(ctx c.Context, d *net.Dialer, r *net.Resolver, td *tls.Dialer, conn *tls.Conn, srv *http.Server) {
	_, _ = d.DialContext(c.WithoutCancel(ctx), "tcp", "example.org:80")   // want "detached context reaches DialContext"
	_, _ = r.LookupHost(c.WithoutCancel(ctx), "example.org")              // want "detached context reaches LookupHost"
	_, _ = td.DialContext(c.WithoutCancel(ctx), "tcp", "example.org:443") // want "detached context reaches DialContext"
	_ = conn.HandshakeContext(c.WithoutCancel(ctx))                       // want "detached context reaches HandshakeContext"
	_ = srv.Shutdown(c.WithoutCancel(ctx))                                // want "detached context reaches Shutdown"
	bounded, cancel := c.WithTimeout(c.WithoutCancel(ctx), time.Second)
	defer cancel()
	_, _ = r.LookupHost(bounded, "example.org")
	_, _ = td.DialContext(bounded, "tcp", "example.org:443")
	_ = conn.HandshakeContext(bounded)
	_ = srv.Shutdown(bounded)
}

// A bounded child does not excuse another use of its detached parent.
func mixed(ctx c.Context, db *dbAlias) {
	free := c.WithoutCancel(ctx)
	bounded, cancel := c.WithTimeout(free, time.Second)
	defer cancel()
	_ = db.PingContext(bounded)
	_ = db.PingContext(free) // want "detached context reaches PingContext"
}

// Deferred cleanup holds its context in a captured variable.
func cleanup(ctx c.Context, db *dbAlias, srv *http.Server) {
	free := c.WithoutCancel(ctx)
	defer func() {
		_ = db.PingContext(free) // want "detached context reaches PingContext"
		func() {
			_ = srv.Shutdown(free) // want "detached context reaches Shutdown"
		}()
	}()
	_ = db.PingContext(free) // want "detached context reaches PingContext"
}

func boundedCleanup(ctx c.Context, db *dbAlias) {
	free := c.WithoutCancel(ctx)
	defer func() {
		bounded, cancel := c.WithTimeout(free, time.Second)
		defer cancel()
		_ = db.PingContext(bounded)
	}()
}

// A captured variable written twice may hold either value.
func rebound(ctx c.Context, db *dbAlias) {
	cleanup := c.WithoutCancel(ctx)
	bounded, cancel := c.WithTimeout(cleanup, time.Second)
	defer cancel()
	cleanup = bounded
	defer func() { _ = db.PingContext(cleanup) }()
}

func reboundInside(ctx c.Context, db *dbAlias) {
	cleanup := c.WithoutCancel(ctx)
	func() { cleanup = ctx }()
	defer func() { _ = db.PingContext(cleanup) }()
}

// The only assignment reads the variable itself; the check must still end.
func selfReferential(db *dbAlias, key string) {
	var chained c.Context
	grow := func() { chained = c.WithValue(chained, key, key) }
	grow()
	if chained != nil {
		_ = db.PingContext(chained)
	}
	defer func() {
		if chained != nil {
			_ = db.PingContext(chained)
		}
	}()
}

func capturedCaller(ctx c.Context, db *dbAlias) {
	defer func() { _ = db.PingContext(ctx) }()
}

func safe(ctx c.Context, db *dbAlias, limit time.Time) {
	free := c.WithoutCancel(ctx)
	bounded, cancel := c.WithDeadlineCause(free, limit, nil)
	defer cancel()
	_ = db.PingContext(bounded)
	short, stop := c.WithTimeout(free, time.Second)
	defer stop()
	_ = db.PingContext(short)
	_ = db.PingContext(ctx)
	_, _ = http.NewRequestWithContext(free, "GET", "https://example.org", nil)
	fake[int]{}.PingContext(free)
	free = ctx
	_ = db.PingContext(free)
}
