package termtext

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
)

// WriteTable writes rows to w as left-aligned columns, two spaces apart. It
// measures values in terminal cells, so wide characters stay aligned.
//
// Uneven rows follow text/tabwriter's rules. A row's last value does not widen
// its column, and a row that ends early splits the table: the columns from its
// last value onward are aligned separately above and below it.
//
// SanitizeLine cleans each value, which keeps it on its row and removes any
// color.
func WriteTable(w io.Writer, rows [][]string) error {
	// tabwriter counts runes, so it lays out a stand-in for each value that has
	// one rune per terminal cell.
	const standIn = "x"

	cells := make([][]string, len(rows))
	var layout strings.Builder
	tw := tabwriter.NewWriter(&layout, 0, 0, 2, ' ', 0)
	for i, row := range rows {
		cells[i] = make([]string, len(row))
		standIns := make([]string, len(row))
		for j, value := range row {
			cells[i][j] = SanitizeLine(value)
			standIns[j] = strings.Repeat(standIn, DisplayWidth(cells[i][j]))
		}
		if _, err := fmt.Fprintln(tw, strings.Join(standIns, "\t")); err != nil {
			return fmt.Errorf("lay out table: %w", err)
		}
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("lay out table: %w", err)
	}

	// Values may contain the stand-in letter, so swap them in by position.
	rest := layout.String()
	var table strings.Builder
	for _, row := range cells {
		for _, value := range row {
			width := DisplayWidth(value)
			if width > 0 {
				gap := strings.Index(rest, standIn)
				table.WriteString(rest[:gap])
				rest = rest[gap:]
			}
			table.WriteString(value)
			rest = rest[width:]
		}
		end := strings.IndexByte(rest, '\n') + 1
		table.WriteString(rest[:end])
		rest = rest[end:]
	}

	if _, err := io.WriteString(w, table.String()); err != nil {
		return fmt.Errorf("write table: %w", err)
	}
	return nil
}
