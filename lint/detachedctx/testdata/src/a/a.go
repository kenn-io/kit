package a

import (
	c "context"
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

func network(ctx c.Context, d *net.Dialer) {
	_, _ = d.DialContext(c.WithoutCancel(ctx), "tcp", "example.org:80") // want "give it its own deadline with context.WithTimeout"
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
