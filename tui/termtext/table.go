package termtext

import (
	"fmt"
	"io"
	"strings"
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
	const gap = 2

	cells := make([][]string, len(rows))
	widths := make([][]int, len(rows))
	columns := 0
	for i, row := range rows {
		cells[i] = make([]string, len(row))
		widths[i] = make([]int, len(row))
		for j, value := range row {
			cells[i][j] = SanitizeLine(value)
			widths[i][j] = DisplayWidth(cells[i][j])
		}
		columns = max(columns, len(row))
	}

	// A column runs over adjacent rows that have a value after it, and each
	// such run is padded to its own widest value.
	for j := range columns - 1 {
		for start := 0; start < len(cells); start++ {
			end, widest := start, 0
			for ; end < len(cells) && j < len(cells[end])-1; end++ {
				widest = max(widest, widths[end][j])
			}
			for ; start < end; start++ {
				cells[start][j] += strings.Repeat(" ", widest-widths[start][j]+gap)
			}
		}
	}

	var table strings.Builder
	for _, row := range cells {
		for _, value := range row {
			table.WriteString(value)
		}
		table.WriteByte('\n')
	}

	if _, err := io.WriteString(w, table.String()); err != nil {
		return fmt.Errorf("write table: %w", err)
	}
	return nil
}
