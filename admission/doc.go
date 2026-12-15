// Package admission reserves several resources atomically for concurrent work.
//
// [golang.org/x/sync/semaphore.Weighted] manages one resource. With a separate
// semaphore for each resource, a job can take the last worker while it waits
// for memory. Weighted also keeps its usage private, so reporting usage would
// require a second set of counters. A [Pool] uses one lock to reserve a worker
// and memory together or leave both untouched. [Pool.Snapshot] reads the same
// counters that decide which jobs can run.
//
// A request may learn its full cost in stages. For example, a server can
// reserve an input slot before it knows the token count. [Reservation.Grow]
// counts earlier charges to that request. It returns [ErrTooLarge] if the
// request alone exceeds a limit and [ErrBusy] if earlier work is in the way.
//
// semaphore.go adapts the FIFO queue and cancellation logic from
// golang.org/x/sync/semaphore. The queue grants a whole reservation at a time.
// It stops at the first request that cannot fit so a stream of small requests
// cannot starve a large one. This can leave capacity idle while that request
// waits. admission.go holds the resource accounting and pool lifecycle.
package admission
