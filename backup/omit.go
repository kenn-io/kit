package backup

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"runtime"
	"slices"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
)

// TableOmitter is an optional FrozenView capability. It names tables whose
// rows the application can rebuild, such as the shadow tables of a full-text
// index. The snapshot does not store their pages or the pages of their
// indexes, and it does not store free pages.
//
// The schema of a restored database still names the omitted tables, but their
// pages are blank, so reading them fails. App.RestoredStats and
// App.RestoredContentPaths must not read them. Before any other use, the
// application must copy the remaining tables into a new database, for example by
// running VACUUM INTO after it deletes the rows of sqlite_schema whose tbl_name is
// an omitted table, which includes the indexes. It must also delete the virtual
// table that an omitted table belongs to, and the triggers and views that use it.
// Restore therefore needs AllowOmittedTables.
//
// The names are those of ordinary tables in sqlite_schema, not of virtual tables.
type TableOmitter interface {
	OmittedTables(ctx context.Context) ([]string, error)
}

// omittedTables returns the sorted names of the tables that view omits.
func omittedTables(ctx context.Context, view FrozenView) ([]string, error) {
	omitter, ok := view.(TableOmitter)
	if !ok {
		return nil, nil
	}
	names, err := omitter.OmittedTables(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup: listing omitted tables: %w", err)
	}
	names = slices.Clone(names)
	slices.Sort(names)
	return slices.Compact(names), nil
}

// SQLite's header keeps the first free page and the number of free pages here.
const freeListOffset, freeListEnd = 32, 40

// keptPagesReader reads a database file with every page outside keep blank. It
// also blanks the free-page list, which would name blank pages.
type keptPagesReader struct {
	file     io.ReaderAt
	pageSize int64
	keep     *pageSet
}

// ReadAt implements io.ReaderAt. It reads only the kept pages from the file.
func (r *keptPagesReader) ReadAt(buf []byte, off int64) (int, error) {
	for done := int64(0); done < int64(len(buf)); {
		page := (off + done) / r.pageSize
		kept := r.keep.has(uint64(page))
		end := page + 1
		for end*r.pageSize < off+int64(len(buf)) && r.keep.has(uint64(end)) == kept {
			end++
		}
		part := buf[done:min(end*r.pageSize-off, int64(len(buf)))]
		if !kept {
			clear(part)
		} else if n, err := r.file.ReadAt(part, off+done); err != nil {
			return int(done) + n, err
		}
		done += int64(len(part))
	}
	for i := max(off, freeListOffset); i < min(off+int64(len(buf)), freeListEnd); i++ {
		buf[i-off] = 0
	}
	return len(buf), nil
}

// pageSet is a fixed-size set of zero-based page numbers that goroutines can
// add to at the same time.
type pageSet struct {
	words []atomic.Uint64
	count uint64
}

func newPageSet(count uint64) *pageSet {
	return &pageSet{words: make([]atomic.Uint64, (count+63)/64), count: count}
}

func (s *pageSet) has(page uint64) bool {
	return page < s.count && s.words[page/64].Load()&(1<<(page%64)) != 0
}

func (s *pageSet) len() uint64 {
	total := 0
	for i := range s.words {
		total += bits.OnesCount64(s.words[i].Load())
	}
	return uint64(total)
}

// add reports whether the page was absent.
func (s *pageSet) add(page uint64) bool {
	bit := uint64(1) << (page % 64)
	return s.words[page/64].Or(bit)&bit == 0
}

// findKeptPages returns every page that the tables outside omit use.
//
// A blank page is lost for good. Every page must therefore have a sound structure
// and belong to one table or be free: a page that belongs to nothing, or a gap in
// a page, can hold rows that damage cut off.
//
// SQLite's quick_check finds more, such as an index that disagrees with its table.
// It is not used here, because it reads one page at a time. That took 24 minutes
// on a 100 GB database, and the write-ahead log of the application grows meanwhile.
// What only quick_check finds is as unreadable in the original as in the backup.
func findKeptPages(ctx context.Context, file io.ReaderAt, session *FrozenSession, omit []string, jobs int) (*pageSet, error) {
	keepRoots, omitRoots, err := tableRoots(ctx, session.Tx(), omit)
	if err != nil {
		return nil, err
	}
	header := make([]byte, 100)
	if _, err := file.ReadAt(header, 0); err != nil {
		return nil, fmt.Errorf("backup: reading database header: %w", err)
	}
	if binary.BigEndian.Uint32(header[52:]) != 0 {
		return nil, errors.New("backup: omitting tables from an auto-vacuum database is not supported")
	}
	w := newPageWalker(file, int(session.PageSize), int(header[20]), session.PageCount)
	if w.usable < 480 {
		return nil, errors.New("backup: the database header is damaged")
	}
	if jobs > 0 {
		w.jobs = jobs
	}
	if err := w.walk(ctx, keepRoots, 1); err != nil {
		return nil, fmt.Errorf("backup: following the tables to keep: %w", err)
	}
	keep := w.found
	w.found, w.earlier = newPageSet(session.PageCount), keep
	if err := w.walk(ctx, omitRoots, 1); err != nil {
		return nil, fmt.Errorf("backup: following the omitted tables: %w", err)
	}
	if err := w.claimFreePages(ctx, binary.BigEndian.Uint32(header[freeListOffset:]), binary.BigEndian.Uint32(header[freeListOffset+4:])); err != nil {
		return nil, fmt.Errorf("backup: reading the free-page list: %w", err)
	}
	if known := keep.len() + w.found.len(); known != session.PageCount {
		return nil, fmt.Errorf("backup: the database is damaged: %d of its %d pages belong to no table", session.PageCount-known, session.PageCount)
	}
	return keep, nil
}

// tableRoots returns the root pages of the tables and indexes to keep and to omit.
func tableRoots(ctx context.Context, tx *sql.Tx, omit []string) (keep, omitted []treePage, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT type, name, tbl_name, rootpage FROM sqlite_master WHERE rootpage > 0")
	if err != nil {
		return nil, nil, fmt.Errorf("backup: listing table roots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	keep = []treePage{rootPage(1)}
	missing := slices.Clone(omit)
	for rows.Next() {
		var kind, name, table string
		var root uint32
		if err := rows.Scan(&kind, &name, &table, &root); err != nil {
			return nil, nil, fmt.Errorf("backup: reading table root: %w", err)
		}
		if !slices.Contains(omit, table) {
			keep = append(keep, rootPage(root))
			continue
		}
		omitted = append(omitted, rootPage(root))
		if kind == "table" {
			missing = slices.DeleteFunc(missing, func(s string) bool { return s == name })
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("backup: listing table roots: %w", err)
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("backup: omitted tables %q are not ordinary tables in the database", missing)
	}
	return keep, omitted, nil
}

// pageWalker follows b-trees as the SQLite file format defines them
// (https://www.sqlite.org/fileformat2.html). Its page numbers start at 1, as
// in the file; pageSet counts from 0.
type pageWalker struct {
	file     io.ReaderAt
	pageSize int
	usable   int
	jobs     int
	// found collects the pages of a walk. None of them may be in earlier.
	found, earlier *pageSet
}

func newPageWalker(file io.ReaderAt, pageSize, reserved int, pageCount uint64) *pageWalker {
	w := &pageWalker{
		file: file, pageSize: pageSize, usable: pageSize - reserved,
		found: newPageSet(pageCount), earlier: newPageSet(0),
		jobs: 4 * runtime.GOMAXPROCS(0),
	}
	// SQLite puts its file locks at this offset and never uses the page there. A
	// reference to it is damage.
	if lockPage := uint64(1<<30) / uint64(pageSize); lockPage < pageCount {
		w.found.add(lockPage)
	}
	return w
}

// walk finds the given pages and everything below them. It finishes one part of
// a level before the next, so that its memory does not grow with the database: a
// list of all pages of a 100 GB database takes more than 1 GB.
func (w *pageWalker) walk(ctx context.Context, pages []treePage, depth int) error {
	if len(pages) > 0 && depth > maxTreeDepth {
		return fmt.Errorf("database page %d is damaged: its tree is too deep", pages[0].page)
	}
	slices.SortFunc(pages, func(a, b treePage) int { return cmp.Compare(a.page, b.page) }) // read the file in order
	const partBytes = 16 << 20
	size := max(1, partBytes/w.pageSize)
	for len(pages) > 0 {
		part := pages[:min(size, len(pages))]
		pages = pages[len(part):]
		children, err := w.walkPages(ctx, part)
		if err != nil {
			return err
		}
		if len(children) == 0 {
			// This is the lowest level, where nearly all pages are. Its parts
			// add no memory, and reading is faster in long runs.
			size = len(pages)
		}
		if err := w.walk(ctx, children, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// maxTreeDepth is SQLite's own limit.
const maxTreeDepth = 20

// claimFreePages adds the free pages. Each page of the list names the next one,
// and then counts and names other free pages.
func (w *pageWalker) claimFreePages(ctx context.Context, page, want uint32) error {
	buf := make([]byte, w.pageSize)
	before := w.found.len()
	for page != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.claim(page); err != nil {
			return err
		}
		if _, err := w.file.ReadAt(buf, int64(page-1)*int64(w.pageSize)); err != nil {
			return fmt.Errorf("reading database page %d: %w", page, err)
		}
		count := binary.BigEndian.Uint32(buf[4:])
		if uint64(count) > uint64(w.usable/4-2) {
			return fmt.Errorf("database page %d is damaged", page)
		}
		for i := range count {
			if err := w.claim(binary.BigEndian.Uint32(buf[8+4*i:])); err != nil {
				return err
			}
		}
		page = binary.BigEndian.Uint32(buf)
	}
	if got := w.found.len() - before; got != uint64(want) {
		return fmt.Errorf("it holds %d pages, but the database header counts %d", got, want)
	}
	return nil
}

// treePage is a b-tree page to walk, with what its parent says about it.
type treePage struct {
	page uint32
	// kind is the kind of the parent, or 0 for a root.
	kind byte
	// The rows of a table page have keys above low, unless it is the smallest
	// integer, up to and including high.
	low, high int64
}

func rootPage(page uint32) treePage {
	return treePage{page: page, low: math.MinInt64, high: math.MaxInt64}
}

// walkPages finds the given b-tree pages with their overflow pages, and returns
// their children.
func (w *pageWalker) walkPages(ctx context.Context, pages []treePage) ([]treePage, error) {
	batch := min(1024, max(64, len(pages)/w.jobs))
	children := make([][]treePage, (len(pages)+batch-1)/batch)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(w.jobs)
	index := 0
	for part := range slices.Chunk(pages, batch) {
		out := &children[index]
		index++
		g.Go(func() error {
			buf := make([]byte, w.pageSize)
			for _, page := range part {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := w.walkPage(ctx, buf, page, out); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(children...), nil
}

// claim records a page. Two references to one page mean that the file is damaged.
func (w *pageWalker) claim(page uint32) error {
	if page == 0 || uint64(page) > w.found.count {
		return fmt.Errorf("the database refers to page %d, which does not exist", page)
	}
	if w.earlier.has(uint64(page)-1) || !w.found.add(uint64(page)-1) {
		return fmt.Errorf("the database uses page %d twice", page)
	}
	return nil
}

// The kinds of b-tree page.
const (
	indexInterior = 2
	tableInterior = 5
	indexLeaf     = 10
	tableLeaf     = 13
)

func (w *pageWalker) walkPage(ctx context.Context, buf []byte, at treePage, children *[]treePage) error {
	if err := w.claim(at.page); err != nil {
		return err
	}
	if _, err := w.file.ReadAt(buf, int64(at.page-1)*int64(w.pageSize)); err != nil {
		return fmt.Errorf("reading database page %d: %w", at.page, err)
	}
	damaged := func(what string) error { return fmt.Errorf("database page %d is damaged: %s", at.page, what) }
	data := buf[:w.usable]
	start := 0
	if at.page == 1 {
		start = 100
	}
	kind := data[start]
	headerSize := 8
	interior := kind == indexInterior || kind == tableInterior
	if interior {
		headerSize = 12
	} else if kind != indexLeaf && kind != tableLeaf {
		return damaged("unknown kind")
	}
	inTable := kind == tableInterior || kind == tableLeaf
	if at.kind != 0 && inTable != (at.kind == tableInterior) {
		return damaged("it belongs to another tree")
	}
	cells := int(binary.BigEndian.Uint16(data[start+3:]))
	pointers := start + headerSize
	if pointers+2*cells > len(data) {
		return damaged("too many cells")
	}
	used := make([]span, 0, cells+1)
	low := at.low
	for i := range cells {
		first := int(binary.BigEndian.Uint16(data[pointers+2*i:]))
		cell := first
		child := treePage{kind: kind, low: low, high: at.high}
		if interior {
			if cell+4 > len(data) {
				return damaged("a cell ends outside it")
			}
			child.page = binary.BigEndian.Uint32(data[cell:])
			cell += 4
		}
		var payload uint64
		if kind != tableInterior {
			var n int
			if payload, n = sqliteVarint(data, cell); n == 0 {
				return damaged("a cell ends outside it")
			}
			cell += n
		}
		if inTable {
			key, n := sqliteVarint(data, cell)
			if n == 0 {
				return damaged("a cell ends outside it")
			}
			cell += n
			row := int64(key)
			if row > at.high || row < low || row == low && low != math.MinInt64 {
				return damaged("its rows are out of order")
			}
			low, child.high = row, row
		}
		if interior {
			*children = append(*children, child)
		}
		if kind != tableInterior {
			local := w.localPayload(payload, kind == tableLeaf)
			cell += local
			if uint64(local) < payload {
				if cell+4 > len(data) {
					return damaged("a cell ends outside it")
				}
				if err := w.claimOverflow(ctx, binary.BigEndian.Uint32(data[cell:]), payload-uint64(local)); err != nil {
					return err
				}
				cell += 4
			}
		}
		used = append(used, span{first, max(cell, first+4)}) // SQLite gives a cell at least 4 bytes
	}
	if interior {
		*children = append(*children, treePage{
			page: binary.BigEndian.Uint32(data[start+8:]), kind: kind, low: low, high: at.high,
		})
	}
	if !spaceAddsUp(data, start, pointers+2*cells, used) {
		return damaged("its cells do not fill the space in use")
	}
	return nil
}

// span is a range of bytes in a page.
type span struct{ start, end int }

// spaceAddsUp reports whether the cells, the free blocks, and the recorded
// number of lost bytes fill the content area of a page exactly. A cell that the
// page no longer counts, and with it a whole branch of the tree, leaves a gap.
func spaceAddsUp(data []byte, start, pointersEnd int, used []span) bool {
	content := int(binary.BigEndian.Uint16(data[start+5:]))
	if content == 0 {
		content = 65536
	}
	if content < pointersEnd || content > len(data) {
		return false
	}
	for block := int(binary.BigEndian.Uint16(data[start+1:])); block != 0; {
		if block+4 > len(data) {
			return false
		}
		next, size := int(binary.BigEndian.Uint16(data[block:])), int(binary.BigEndian.Uint16(data[block+2:]))
		if size < 4 || next != 0 && next < block+size {
			return false
		}
		used = append(used, span{block, block + size})
		block = next
	}
	slices.SortFunc(used, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	end, lost := content, 0
	for _, s := range used {
		if s.start < end {
			return false
		}
		lost += s.start - end
		end = s.end
	}
	return end <= len(data) && lost+len(data)-end == int(data[start+7])
}

// localPayload returns how much of a payload its b-tree page holds.
func (w *pageWalker) localPayload(payload uint64, tableLeaf bool) int {
	limit := w.usable - 35
	if !tableLeaf {
		limit = (w.usable-12)*64/255 - 23
	}
	if payload <= uint64(limit) {
		return int(payload)
	}
	least := (w.usable-12)*32/255 - 23
	local := least + int((payload-uint64(least))%uint64(w.usable-4))
	if local > limit {
		return least
	}
	return local
}

// claimOverflow follows the chain of pages that holds the rest of a payload.
func (w *pageWalker) claimOverflow(ctx context.Context, page uint32, remaining uint64) error {
	var next [4]byte
	content := uint64(w.usable - 4)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.claim(page); err != nil {
			return err
		}
		if _, err := w.file.ReadAt(next[:], int64(page-1)*int64(w.pageSize)); err != nil {
			return fmt.Errorf("reading database page %d: %w", page, err)
		}
		following := binary.BigEndian.Uint32(next[:])
		if remaining <= content {
			if following != 0 {
				return fmt.Errorf("database page %d is damaged: it continues a value that ends there", page)
			}
			return nil
		}
		remaining -= content
		page = following
	}
}

// sqliteVarint decodes the integer at off. It returns length 0 at the end of data.
func sqliteVarint(data []byte, off int) (value uint64, length int) {
	for i := range 9 {
		if off+i >= len(data) {
			return 0, 0
		}
		b := data[off+i]
		if i == 8 {
			return value<<8 | uint64(b), 9
		}
		value = value<<7 | uint64(b&0x7f)
		if b < 0x80 {
			return value, i + 1
		}
	}
	return 0, 0
}
