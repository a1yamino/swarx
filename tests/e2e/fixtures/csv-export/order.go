package csvexport

import (
	"fmt"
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
