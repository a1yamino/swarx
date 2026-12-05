// Package csvexport writes customer orders as CSV for the finance team's
// spreadsheet import.
package csvexport

import (
	"fmt"
	"io"
	"strings"
)

// Export writes the header followed by one row per order. Every line,
// including the last one, ends with "\n".
func Export(w io.Writer, orders []Order) error {
	rows := make([]string, 0, len(orders))
	for _, o := range orders {
		rows = append(rows, fmt.Sprintf("%d,%s,%s", o.ID, o.Customer, FormatAmount(o.AmountCents)))
	}

	var b strings.Builder
	b.WriteString(Header)
	b.WriteString("\n")
	b.WriteString(strings.Join(rows, "\n"))
	b.WriteString("\n")

	_, err := io.WriteString(w, b.String())
	return err
}
