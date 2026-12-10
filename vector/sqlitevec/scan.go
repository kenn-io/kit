package sqlitevec

import (
	"cmp"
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

// maxScanRescoreCandidates and maxScanRescoreBytes bound each vec0 rescore
// batch by both candidate count and copied vector data.
const (
	maxScanRescoreCandidates = 32768
	maxScanRescoreBytes      = 96 << 20
)

// scanHelpers is the process-wide CPU budget for scan helpers, shared by every
// store. A read never blocks on it: it takes what is free and, with too little
// free, falls back to vec0.
var scanHelpers = semaphore.NewWeighted(int64(max(1, runtime.GOMAXPROCS(0)/2)))

// scanNeighbor is one raw neighbor.
type scanNeighbor struct {
	rowid       int64
	distance    float32
	vectorIndex int
}

// compareNeighbors orders by distance then rowid.
func compareNeighbors(a, b scanNeighbor) int {
	return cmp.Or(cmp.Compare(a.distance, b.distance), cmp.Compare(a.rowid, b.rowid))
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

// scanKNN returns the n nearest rowids and vec0 distances of a cosine
// generation. It reads vec0's storage directly: the rows of the `_chunks`
// shadow table (valid-slot bits and int64 rowids) joined to `_vector_chunks00`
// (float32 components). It ranks candidates that can reach the current top n
// with vec0's cosine function. ok is false when the read should use vec0 MATCH
// instead, as for a main database held in memory.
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
	chunks, err := s.scanChunkIDs(ctx, layout)
	if err != nil {
		return nil, false, err
	}
	if len(chunks) < 2 {
		return nil, false, nil
	}
	helpers := maxScanHelpers
	if stats := s.db.Stats(); stats.MaxOpenConnections > 0 {
		helpers = min(helpers, stats.MaxOpenConnections-stats.InUse-1)
	}
	helpers = min(helpers, len(chunks)-1)
	if mode == 1 {
		helpers = min(max(helpers, 2), len(chunks)-1)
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
		chunkRange := chunks[w*len(chunks)/workers : (w+1)*len(chunks)/workers]
		var err error
		if results[w], err = s.scanRange(ctx, layout, query, qmag, chunkRange, n); err != nil {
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

type scanChunk struct {
	id   int64
	size int
}

// scanChunkIDs lists the generation's vec0 chunk ids and slot counts in order.
func (s *Store[K, G]) scanChunkIDs(ctx context.Context, layout generationLayout) ([]scanChunk, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT chunk_id, size FROM %s_chunks ORDER BY chunk_id`, s.vecTable(layout.ordinal)))
	if err != nil {
		return nil, fmt.Errorf("sqlitevec: list vector chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var chunks []scanChunk
	for rows.Next() {
		var chunk scanChunk
		if err := rows.Scan(&chunk.id, &chunk.size); err != nil {
			return nil, fmt.Errorf("sqlitevec: scan vector chunk id: %w", err)
		}
		chunks = append(chunks, chunk)
	}
	return chunks, rows.Err()
}

// scanRange processes bounded chunk batches and keeps the exact n nearest.
func (s *Store[K, G]) scanRange(ctx context.Context, layout generationLayout, query vector.Vector, qmag float32, chunks []scanChunk, n int) ([]scanNeighbor, error) {
	var exact []scanNeighbor
	maxBatch := min(maxScanRescoreCandidates, max(1, maxScanRescoreBytes/4/layout.dimension))
	for start := 0; start < len(chunks); {
		end, slots := start, 0
		for end < len(chunks) && (end == start || slots+chunks[end].size <= maxBatch) {
			slots += chunks[end].size
			end++
		}
		batch, err := s.scanChunkBatch(ctx, layout, query, qmag, chunks[start:end], n)
		if err != nil {
			return nil, err
		}
		exact = mergeNeighbors(exact, batch, n)
		start = end
	}
	return exact, nil
}

// scanChunkBatch scans a bounded set of chunks. It closes the source rows
// before asking vec0 to rank the copied candidates.
func (s *Store[K, G]) scanChunkBatch(ctx context.Context, layout generationLayout, query vector.Vector, qmag float32, chunks []scanChunk, n int) ([]scanNeighbor, error) {
	table := s.vecTable(layout.ordinal)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT c.size, c.validity, c.rowids, v.vectors FROM %[1]s_vector_chunks00 v JOIN %[1]s_chunks c ON c.chunk_id = v.rowid
 WHERE v.rowid BETWEEN ? AND ?`, table), chunks[0].id, chunks[len(chunks)-1].id)
	if err != nil {
		return nil, fmt.Errorf("sqlitevec: scan vector chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	maxBatch := min(maxScanRescoreCandidates, max(1, maxScanRescoreBytes/4/layout.dimension))
	slots := 0
	for _, chunk := range chunks {
		slots += chunk.size
	}
	capacity := min(slots, maxBatch, max(2*n, 256))
	top := scanCandidates{
		n: n, margin: 4 * float64(layout.dimension) * 0x1p-24, dimension: layout.dimension,
		buf: make([]scanNeighbor, 0, capacity), vectors: make([]byte, 0, capacity*layout.dimension*4),
	}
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
			top.add(int64(binary.NativeEndian.Uint64(rowids[slot*8:])), distance, vec)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlitevec: read vector chunks: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("sqlitevec: close vector chunks: %w", err)
	}
	return s.rescoreNeighbors(ctx, query, top.result(), top.vectors, n)
}

// cosineDistance follows sqlite-vec's distance_cosine_float: float32 products
// and sums in index order, double square roots, and a float32 result. Each
// product is converted to float32 before it is added, which keeps Go from
// fusing the multiply-add on any architecture.
//
// vec0's compiler may fuse, so each estimate is within 2*d*2^-24 of vec0's
// distance, absolute, for d dimensions. scanCandidates keeps candidates within
// twice that bound of its estimate cutoff, then vec0 ranks them exactly.
func cosineDistance(query vector.Vector, qmag float32, vec []byte) float32 {
	var dot, mag float32
	for i, q := range query {
		x := math.Float32frombits(binary.NativeEndian.Uint32(vec[i*4:]))
		dot += float32(x * q)
		mag += float32(x * x)
	}
	return float32(1 - float64(dot)/(math.Sqrt(float64(mag))*math.Sqrt(float64(qmag))))
}

// scanCandidates keeps the n smallest estimates and candidates near their
// cutoff until vec0 can rank the bounded chunk batch exactly.
type scanCandidates struct {
	n         int
	margin    float64
	dimension int
	buf       []scanNeighbor
	vectors   []byte
	bound     scanNeighbor
	full      bool
}

func (t *scanCandidates) add(rowid int64, distance float32, vec []byte) {
	if t.full && float64(distance) > float64(t.bound.distance)+t.margin {
		return
	}
	index := len(t.vectors) / (t.dimension * 4)
	t.vectors = append(t.vectors, vec...)
	t.buf = append(t.buf, scanNeighbor{rowid: rowid, distance: distance, vectorIndex: index})
	if len(t.buf) == cap(t.buf) {
		t.trim()
	}
}

func (t *scanCandidates) trim() {
	slices.SortFunc(t.buf, compareNeighbors)
	t.buf = trimNearCutoff(t.buf, t.n, t.margin)
	vectorSize := t.dimension * 4
	if len(t.buf) < len(t.vectors)/vectorSize {
		byVector := slices.Clone(t.buf)
		slices.SortFunc(byVector, func(a, b scanNeighbor) int { return cmp.Compare(a.vectorIndex, b.vectorIndex) })
		indexes := make([]int, len(t.vectors)/vectorSize)
		for i, neighbor := range byVector {
			start := neighbor.vectorIndex * vectorSize
			copy(t.vectors[i*vectorSize:(i+1)*vectorSize], t.vectors[start:start+vectorSize])
			indexes[neighbor.vectorIndex] = i
		}
		for i := range t.buf {
			t.buf[i].vectorIndex = indexes[t.buf[i].vectorIndex]
		}
		t.vectors = t.vectors[:len(t.buf)*vectorSize]
	}
	if len(t.buf) >= t.n {
		t.bound, t.full = t.buf[t.n-1], true
	}
}

func (t *scanCandidates) result() []scanNeighbor {
	t.trim()
	return t.buf
}

func trimNearCutoff(neighbors []scanNeighbor, n int, margin float64) []scanNeighbor {
	end := min(n, len(neighbors))
	if end < len(neighbors) {
		cutoff := float64(neighbors[end-1].distance) + margin
		for end < len(neighbors) && float64(neighbors[end].distance) <= cutoff {
			end++
		}
	}
	return neighbors[:end]
}

func mergeNeighbors(a, b []scanNeighbor, n int) []scanNeighbor {
	merged := slices.Clone(a)
	merged = append(merged, b...)
	slices.SortFunc(merged, compareNeighbors)
	return merged[:min(n, len(merged))]
}

// rescoreNeighbors uses vec0's cosine function to rank candidates whose
// scan estimates could beat the exact top n.
func (s *Store[K, G]) rescoreNeighbors(ctx context.Context, query vector.Vector, neighbors []scanNeighbor, vectors []byte, n int) ([]scanNeighbor, error) {
	if len(neighbors) == 0 {
		return nil, nil
	}
	refs := make([]struct {
		Index int   `json:"index"`
		RowID int64 `json:"rowid"`
	}, len(neighbors))
	for i, neighbor := range neighbors {
		refs[i].Index = neighbor.vectorIndex
		refs[i].RowID = neighbor.rowid
	}
	list, err := json.Marshal(refs)
	if err != nil {
		return nil, fmt.Errorf("sqlitevec: encode candidate rowids: %w", err)
	}
	_, queryValue, _ := vectorValue(query)
	rows, err := s.db.QueryContext(ctx, `WITH r AS MATERIALIZED (
	 SELECT CAST(json_extract(value, '$.index') AS INTEGER) AS k,
	        CAST(json_extract(value, '$.rowid') AS INTEGER) AS rowid FROM json_each(?)),
 v AS MATERIALIZED (SELECT vec_f32(?) AS vectors)
 SELECT r.rowid, vec_distance_cosine(
   vec_slice(v.vectors, r.k * ?, (r.k + 1) * ?), vec_f32(?)) AS distance
 FROM r CROSS JOIN v ORDER BY distance, r.rowid LIMIT ?`, string(list), vectors, len(query), len(query), queryValue, n)
	if err != nil {
		return nil, fmt.Errorf("sqlitevec: rescore scan candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	rescored := make([]scanNeighbor, 0, min(n, len(neighbors)))
	for rows.Next() {
		var neighbor scanNeighbor
		var distance float64
		if err := rows.Scan(&neighbor.rowid, &distance); err != nil {
			return nil, fmt.Errorf("sqlitevec: scan rescored candidate: %w", err)
		}
		neighbor.distance = float32(distance)
		rescored = append(rescored, neighbor)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlitevec: read rescored candidates: %w", err)
	}
	slices.SortFunc(rescored, compareNeighbors)
	return rescored[:min(n, len(rescored))], nil
}

// scanKNNSource is the knn CTE body for scanned neighbors. It binds the rowid
// list as JSON and the vec0-rescored distances as a float32 blob. The final
// limit keeps both paths' argument lists identical.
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
