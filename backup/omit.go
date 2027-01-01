package backup

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
)

// TableOmitter is an optional FrozenView capability. It names tables whose
// rows the application can rebuild, such as the shadow tables of a full-text
// index. The snapshot does not store their pages or the pages of their
// indexes, and it does not store free pages.
//
// The schema of a restored database still names the omitted tables, but their
// pages are blank, so reading them fails. Before any other use, the application
// must copy the remaining tables into a new database, for example by removing
// the omitted tables from sqlite_schema and running VACUUM INTO.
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
// A blank page is lost for good, so all doubt is an error. SQLite must find the
// tables to keep healthy, and every other page must belong to an omitted table
// or be free. A page that belongs to nothing can hold rows that damage cut off.
func findKeptPages(ctx context.Context, file io.ReaderAt, session *FrozenSession, omit []string) (*pageSet, error) {
	tables, keepRoots, omitRoots, err := tableRoots(ctx, session.Tx(), omit)
	if err != nil {
		return nil, err
	}
	if err := checkTables(ctx, session.Tx(), tables); err != nil {
		return nil, err
	}
	header := make([]byte, 100)
	if _, err := file.ReadAt(header, 0); err != nil {
		return nil, fmt.Errorf("backup: reading database header: %w", err)
	}
	if binary.BigEndian.Uint32(header[52:]) != 0 {
		return nil, errors.New("backup: omitting tables from an auto-vacuum database is not supported")
	}
	w := &pageWalker{
		file: file, pageSize: int(session.PageSize), usable: int(session.PageSize) - int(header[20]),
		found: newPageSet(session.PageCount), earlier: newPageSet(0),
	}
	if err := w.walk(ctx, keepRoots); err != nil {
		return nil, err
	}
	keep := w.found
	w.found, w.earlier = newPageSet(session.PageCount), keep
	if err := w.walk(ctx, omitRoots); err != nil {
		return nil, err
	}
	if err := w.claimFreePages(ctx, binary.BigEndian.Uint32(header[freeListOffset:])); err != nil {
		return nil, fmt.Errorf("backup: reading the free-page list: %w", err)
	}
	known := keep.len() + w.found.len()
	// SQLite never uses the page at this offset, where it puts file locks.
	const lockOffset = 1 << 30
	if session.PageCount > lockOffset/uint64(session.PageSize) {
		known++
	}
	if known != session.PageCount {
		return nil, fmt.Errorf("backup: the database is damaged: %d of its %d pages belong to no table", session.PageCount-known, session.PageCount)
	}
	return keep, nil
}

// tableRoots returns the tables to keep, and the root pages of the tables and
// indexes to keep and to omit.
func tableRoots(ctx context.Context, tx *sql.Tx, omit []string) (tables []string, keep, omitted []uint32, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT type, name, tbl_name, rootpage FROM sqlite_master WHERE rootpage > 0")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("backup: listing table roots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tables, keep = []string{"sqlite_schema"}, []uint32{1}
	missing := slices.Clone(omit)
	for rows.Next() {
		var kind, name, table string
		var root uint32
		if err := rows.Scan(&kind, &name, &table, &root); err != nil {
			return nil, nil, nil, fmt.Errorf("backup: reading table root: %w", err)
		}
		if slices.Contains(omit, table) {
			omitted = append(omitted, root)
			missing = slices.DeleteFunc(missing, func(s string) bool { return kind == "table" && s == name })
			continue
		}
		keep = append(keep, root)
		if kind == "table" {
			tables = append(tables, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("backup: listing table roots: %w", err)
	}
	if len(missing) > 0 {
		return nil, nil, nil, fmt.Errorf("backup: omitted tables %q are not ordinary tables in the database", missing)
	}
	return tables, keep, omitted, nil
}

// checkTables runs SQLite's own check on each table. It also compares the number
// of rows with the indexes, which still list rows that a table lost.
func checkTables(ctx context.Context, tx *sql.Tx, tables []string) error {
	// A row that breaks a CHECK constraint is not damage.
	if _, err := tx.ExecContext(ctx, "PRAGMA ignore_check_constraints = ON"); err != nil {
		return fmt.Errorf("backup: preparing to check the tables: %w", err)
	}
	for _, table := range tables {
		var result string
		query := `PRAGMA quick_check("` + strings.ReplaceAll(table, `"`, `""`) + `")`
		if err := tx.QueryRowContext(ctx, query).Scan(&result); err != nil {
			return fmt.Errorf("backup: checking table %s: %w", table, err)
		}
		if result != "ok" {
			return fmt.Errorf("backup: table %s is damaged: %s", table, result)
		}
	}
	return nil
}

// pageWalker follows b-trees as the SQLite file format defines them
// (https://www.sqlite.org/fileformat2.html). Its page numbers start at 1, as
// in the file; pageSet counts from 0.
type pageWalker struct {
	file     io.ReaderAt
	pageSize int
	usable   int
	// found collects the pages of a walk. None of them may be in earlier.
	found, earlier *pageSet
}

func (w *pageWalker) walk(ctx context.Context, roots []uint32) (err error) {
	for level := roots; len(level) > 0; {
		if level, err = w.walkLevel(ctx, level); err != nil {
			return fmt.Errorf("backup: following the tables of the database: %w", err)
		}
	}
	return nil
}

// claimFreePages adds the free pages. Each page of the list names the next one,
// and then counts and names other free pages.
func (w *pageWalker) claimFreePages(ctx context.Context, page uint32) error {
	buf := make([]byte, w.pageSize)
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
	return nil
}

// walkLevel finds the given b-tree pages with their overflow pages, and returns
// their children.
func (w *pageWalker) walkLevel(ctx context.Context, pages []uint32) ([]uint32, error) {
	const batch = 1024
	slices.Sort(pages) // read the file in order
	children := make([][]uint32, (len(pages)+batch-1)/batch)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(4 * runtime.GOMAXPROCS(0))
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
				if err := w.walkPage(buf, page, out); err != nil {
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

func (w *pageWalker) walkPage(buf []byte, page uint32, children *[]uint32) error {
	if err := w.claim(page); err != nil {
		return err
	}
	if _, err := w.file.ReadAt(buf, int64(page-1)*int64(w.pageSize)); err != nil {
		return fmt.Errorf("reading database page %d: %w", page, err)
	}
	damaged := func() error { return fmt.Errorf("database page %d is damaged", page) }
	data := buf[:w.usable]
	start := 0
	if page == 1 {
		start = 100
	}
	kind := data[start]
	headerSize := 8
	interior := kind == 2 || kind == 5
	if interior {
		headerSize = 12
		*children = append(*children, binary.BigEndian.Uint32(data[start+8:]))
	} else if kind != 10 && kind != 13 {
		return damaged()
	}
	cells := int(binary.BigEndian.Uint16(data[start+3:]))
	if start+headerSize+2*cells > len(data) {
		return damaged()
	}
	for i := range cells {
		cell := int(binary.BigEndian.Uint16(data[start+headerSize+2*i:]))
		if interior {
			if cell+4 > len(data) {
				return damaged()
			}
			*children = append(*children, binary.BigEndian.Uint32(data[cell:]))
			cell += 4
		}
		if kind == 5 {
			continue // an interior table cell holds only a child and a key
		}
		payload, n := sqliteVarint(data, cell)
		if n == 0 {
			return damaged()
		}
		cell += n
		if kind == 13 {
			if _, n = sqliteVarint(data, cell); n == 0 {
				return damaged()
			}
			cell += n
		}
		local := w.localPayload(payload, kind == 13)
		if uint64(local) == payload {
			continue
		}
		if cell+local+4 > len(data) {
			return damaged()
		}
		next := binary.BigEndian.Uint32(data[cell+local:])
		if err := w.claimOverflow(next, payload-uint64(local)); err != nil {
			return err
		}
	}
	return nil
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

func (w *pageWalker) claimOverflow(page uint32, remaining uint64) error {
	var next [4]byte
	content := uint64(w.usable - 4)
	for {
		if err := w.claim(page); err != nil {
			return err
		}
		if remaining <= content {
			return nil
		}
		remaining -= content
		if _, err := w.file.ReadAt(next[:], int64(page-1)*int64(w.pageSize)); err != nil {
			return fmt.Errorf("reading database page %d: %w", page, err)
		}
		page = binary.BigEndian.Uint32(next[:])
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
