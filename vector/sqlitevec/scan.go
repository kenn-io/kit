package sqlitevec

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/semaphore"

	"go.kenn.io/kit/vector"
)

// maxVec0Window is vec0's largest KNN limit. The scan path serves only windows
// vec0 would also accept, so the error above it stays vec0's.
const maxVec0Window = 4096

// minScanHelpers is the fewest free helpers at which scanning beats one vec0
// MATCH on the same core budget; below it a read uses vec0.
const minScanHelpers = 2

// maxScanHelpers bounds the goroutines one read adds to its own.
const maxScanHelpers = 7

// scanHelpers is the process-wide CPU budget for scan helpers, shared by every
// store. A read never blocks on it: it takes what is free and, with too little
// free, falls back to vec0.
var scanHelpers = semaphore.NewWeighted(int64(max(1, runtime.GOMAXPROCS(0)/2)))

// scanNeighbor is one raw neighbor.
type scanNeighbor struct {
	rowid    int64
	distance float32
}

// neighborLess orders by distance then rowid.
func neighborLess(a, b scanNeighbor) bool {
	if a.distance != b.distance {
		return a.distance < b.distance
	}
	return a.rowid < b.rowid
}

func compareNeighbors(a, b scanNeighbor) int {
	switch {
	case neighborLess(a, b):
		return -1
	case neighborLess(b, a):
		return 1
	}
	return 0
}

// errNaNDistance reports a vector with no cosine distance (all zeros or
// non-finite). vec0 picks among such rows by storage position, so the read
// uses vec0 and returns what it always did.
var errNaNDistance = errors.New("sqlitevec: vector without a cosine distance")

// scanMode and scanAfter let tests force a path and interleave writes between
// the scan and the validating statement.
var (
	scanMode  atomic.Int32 // 0 auto, 1 force scan, 2 force vec0
	scanAfter atomic.Pointer[func()]
)

// scanKNN returns the n nearest rowids and distances of a cosine generation by
// reading vec0's storage directly: the rows of the `_chunks` shadow table
// (valid-slot bits and int64 rowids) joined to `_vector_chunks00` (float32
// components). ok is false when the read should use vec0 MATCH instead, as for
// a main database held in memory.
//
// A vec0 vector never changes, and replacing a document inserts a new
// rowid, so a scanned (rowid, distance) pair stays correct; the caller's final
// statement drops rows deleted or replaced since. If replacement commits after
// the scan, the old rowids are dropped and the new ones may be absent until the
// next read.
func (s *Store[K, G]) scanKNN(ctx context.Context, layout generationLayout, query vector.Vector, n int) (neighbors []scanNeighbor, ok bool, err error) {
	mode := scanMode.Load()
	if layout.metric != vector.MetricCosine || n < 1 || n > maxVec0Window || mode == 2 {
		return nil, false, nil
	}
	inMemory, err := s.mainInMemory(ctx)
	if err != nil || inMemory {
		return nil, false, nil
	}
	ids, err := s.scanChunkIDs(ctx, layout)
	if err != nil {
		return nil, false, err
	}
	if len(ids) < 2 {
		return nil, false, nil
	}
	helpers := maxScanHelpers
	if stats := s.db.Stats(); stats.MaxOpenConnections > 0 {
		helpers = min(helpers, stats.MaxOpenConnections-stats.InUse-1)
	}
	helpers = min(helpers, len(ids)-1)
	if mode == 1 {
		helpers = min(max(helpers, 2), len(ids)-1)
	} else {
		taken := 0
		for taken < helpers && scanHelpers.TryAcquire(1) {
			taken++
		}
		defer scanHelpers.Release(int64(taken))
		if taken < minScanHelpers {
			return nil, false, nil
		}
		helpers = taken
	}
	workers := helpers + 1
	var qmag float32
	for _, c := range query {
		qmag += float32(c * c)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([][]scanNeighbor, workers)
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	scan := func(w int) {
		lo, hi := ids[w*len(ids)/workers], ids[(w+1)*len(ids)/workers-1]
		var err error
		if results[w], err = s.scanRange(ctx, layout, query, qmag, lo, hi, n); err != nil {
			once.Do(func() { firstErr = err; cancel() })
		}
	}
	for w := 1; w < workers; w++ {
		wg.Go(func() { scan(w) })
	}
	scan(0) // the read's own goroutine takes the first range
	wg.Wait()
	if errors.Is(firstErr, errNaNDistance) {
		return nil, false, nil
	}
	if firstErr != nil {
		return nil, false, firstErr
	}
	merged := slices.Concat(results...)
	slices.SortFunc(merged, compareNeighbors)
	return merged[:min(n, len(merged))], true, nil
}

// scanChunkIDs lists the generation's vec0 chunk ids in order.
// mainInMemory reports whether the main database has no file, as with
// `:memory:` or an empty path. Each pooled connection to such a database may
// see its own empty copy, so parallel scan connections could miss the tables.
// Those reads stay on vec0 on the caller's connection.
func (s *Store[K, G]) mainInMemory(ctx context.Context) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`)
	if err != nil {
		return false, fmt.Errorf("sqlitevec: read database list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var file sql.NullString
	if rows.Next() {
		if err := rows.Scan(&file); err != nil {
			return false, fmt.Errorf("sqlitevec: scan database list: %w", err)
		}
	}
	return !file.Valid || file.String == "", rows.Err()
}

func (s *Store[K, G]) scanChunkIDs(ctx context.Context, layout generationLayout) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT chunk_id FROM %s_chunks ORDER BY chunk_id`, s.vecTable(layout.ordinal)))
	if err != nil {
		return nil, fmt.Errorf("sqlitevec: list vector chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("sqlitevec: scan vector chunk id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// scanRange scores every valid slot of the chunks in [lo, hi] and keeps the n
// nearest. One statement is one snapshot, so a chunk's slots, rowids and
// vectors agree.
func (s *Store[K, G]) scanRange(ctx context.Context, layout generationLayout, query vector.Vector, qmag float32, lo, hi int64, n int) ([]scanNeighbor, error) {
	table := s.vecTable(layout.ordinal)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT c.size, c.validity, c.rowids, v.vectors FROM %[1]s_vector_chunks00 v JOIN %[1]s_chunks c ON c.chunk_id = v.rowid
 WHERE v.rowid BETWEEN ? AND ?`, table), lo, hi)
	if err != nil {
		return nil, fmt.Errorf("sqlitevec: scan vector chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	top := newTopNeighbors(n)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var size int
		var validity, rowids, vectors sql.RawBytes
		if err := rows.Scan(&size, &validity, &rowids, &vectors); err != nil {
			return nil, fmt.Errorf("sqlitevec: scan vector chunk: %w", err)
		}
		if size < 0 || len(validity) != (size+7)/8 || len(rowids) != size*8 || len(vectors) != size*layout.dimension*4 {
			return nil, fmt.Errorf("sqlitevec: vector chunk of %d slots has %d validity, %d rowid and %d vector bytes for %d dimensions",
				size, len(validity), len(rowids), len(vectors), layout.dimension)
		}
		for slot := range size {
			if validity[slot/8]&(1<<(slot%8)) == 0 {
				continue
			}
			vec := vectors[slot*layout.dimension*4 : (slot+1)*layout.dimension*4]
			distance := cosineDistance(query, qmag, vec)
			if distance != distance {
				return nil, errNaNDistance
			}
			top.add(scanNeighbor{rowid: int64(binary.NativeEndian.Uint64(rowids[slot*8:])), distance: distance})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlitevec: read vector chunks: %w", err)
	}
	return top.result(), nil
}

// cosineDistance follows sqlite-vec's distance_cosine_float: float32 products
// and sums in index order, double square roots, and a float32 result. Each
// product is converted to float32 before it is added, which keeps Go from
// fusing the multiply-add on any architecture. The result is the same
// everywhere and within one float32 step of vec0 where vec0's compiler fuses.
func cosineDistance(query vector.Vector, qmag float32, vec []byte) float32 {
	var dot, mag float32
	for i, q := range query {
		x := math.Float32frombits(binary.NativeEndian.Uint32(vec[i*4:]))
		dot += float32(x * q)
		mag += float32(x * x)
	}
	return float32(1 - float64(dot)/(math.Sqrt(float64(mag))*math.Sqrt(float64(qmag))))
}

// topNeighbors keeps the n smallest neighbors, trimming a buffer of 2n.
type topNeighbors struct {
	n     int
	buf   []scanNeighbor
	bound scanNeighbor
	full  bool
}

func newTopNeighbors(n int) *topNeighbors { return &topNeighbors{n: n} }

func (t *topNeighbors) add(c scanNeighbor) {
	if t.full && !neighborLess(c, t.bound) {
		return
	}
	t.buf = append(t.buf, c)
	if len(t.buf) >= 2*t.n {
		t.trim()
	}
}

func (t *topNeighbors) trim() {
	slices.SortFunc(t.buf, compareNeighbors)
	t.buf = t.buf[:min(t.n, len(t.buf))]
	if len(t.buf) == t.n {
		t.bound, t.full = t.buf[t.n-1], true
	}
}

func (t *topNeighbors) result() []scanNeighbor {
	t.trim()
	return t.buf
}

// scanKNNSource is the knn CTE body for scanned neighbors. It binds the rowid
// list as JSON and the distances as a float32 blob, so each distance reaches
// SQL exactly as vec0 would return it. The final limit keeps both paths'
// argument lists identical.
const scanKNNSource = `WITH r AS MATERIALIZED (SELECT key AS k, value AS rowid FROM json_each(?)),
 d AS MATERIALIZED (SELECT rowid AS k, value AS distance FROM vec_each(vec_f32(?)))
 SELECT r.rowid, d.distance FROM r JOIN d ON d.k = r.k ORDER BY r.k LIMIT ?`

// scanArgs encodes neighbors for scanKNNSource.
func scanArgs(neighbors []scanNeighbor) ([]any, error) {
	rowids := make([]int64, len(neighbors))
	blob := make([]byte, 4*len(neighbors))
	for i, nb := range neighbors {
		rowids[i] = nb.rowid
		binary.NativeEndian.PutUint32(blob[i*4:], math.Float32bits(nb.distance))
	}
	list, err := json.Marshal(rowids)
	if err != nil {
		return nil, fmt.Errorf("sqlitevec: encode scanned rowids: %w", err)
	}
	return []any{string(list), blob}, nil
}

// knnArgs returns the leading arguments of a candidate statement for window
// raw neighbors: vec0's query vector, or the scanned neighbors. scanned
// reports which, so the statement text matches.
func (s *Store[K, G]) knnArgs(ctx context.Context, layout generationLayout, query vector.Vector, window int) (args []any, scanned bool, err error) {
	neighbors, ok, err := s.scanKNN(ctx, layout, query, window)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return layout.distanceArgs(query), false, nil
	}
	if hook := scanAfter.Load(); hook != nil {
		(*hook)()
	}
	args, err = scanArgs(neighbors)
	if err != nil {
		return nil, false, err
	}
	return args, true, nil
}
