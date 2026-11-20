// Package csvexport writes customer orders as CSV for the finance team's
// spreadsheet import.
package csvexport

import (
	"fmt"
	"io"
	"strings"
)

// Header is the first line of every export.
const Header = "id,customer,amount"

// Order is a single customer order. AmountCents avoids float rounding.
type Order struct {
	ID          int
	Customer    string
	AmountCents int64
}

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

// ExportString is a convenience wrapper around Export.
func ExportString(orders []Order) (string, error) {
	var b strings.Builder
	if err := Export(&b, orders); err != nil {
		return "", err
	}
	return b.String(), nil
}

// FormatAmount renders cents as a decimal string, e.g. 1999 -> "19.99" and
// -50 -> "-0.50".
func FormatAmount(cents int64) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}
