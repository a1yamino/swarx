package csvexport

import (
	"encoding/csv"
	"reflect"
	"strings"
	"testing"
)

func TestExportSimpleOrders(t *testing.T) {
	orders := []Order{
		{ID: 1, Customer: "Alice", AmountCents: 1999},
		{ID: 2, Customer: "Bob", AmountCents: 500},
		{ID: 3, Customer: "Carol", AmountCents: -250},
	}
	want := "id,customer,amount\n" +
		"1,Alice,19.99\n" +
		"2,Bob,5.00\n" +
		"3,Carol,-2.50\n"

	got, err := ExportString(orders)
	if err != nil {
		t.Fatalf("ExportString: %v", err)
	}
	if got != want {
		t.Fatalf("unexpected CSV\n got: %q\nwant: %q", got, want)
	}
}

func TestExportSingleOrder(t *testing.T) {
	got, err := ExportString([]Order{{ID: 42, Customer: "Dave", AmountCents: 7}})
	if err != nil {
		t.Fatalf("ExportString: %v", err)
	}
	want := "id,customer,amount\n42,Dave,0.07\n"
	if got != want {
		t.Fatalf("unexpected CSV\n got: %q\nwant: %q", got, want)
	}
}

// Bug 1: an empty export must contain only the header line.
func TestExportEmptyOrdersWritesOnlyHeader(t *testing.T) {
	for name, orders := range map[string][]Order{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			got, err := ExportString(orders)
			if err != nil {
				t.Fatalf("ExportString: %v", err)
			}
			want := "id,customer,amount\n"
			if got != want {
				t.Fatalf("empty export must be header only\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

// Bug 2: fields containing commas or double quotes must be quoted per
// RFC 4180, so spreadsheet tools read back the original values.
func TestExportEscapesSpecialCharacters(t *testing.T) {
	cases := []struct {
		name     string
		customer string
		wantLine string
	}{
		{"comma", "Acme, Inc.", `7,"Acme, Inc.",12.34`},
		{"double quote", `Bob "The Builder"`, `7,"Bob ""The Builder""",12.34`},
		{"comma and quote", `Acme, "Pro" Ltd.`, `7,"Acme, ""Pro"" Ltd.",12.34`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			order := Order{ID: 7, Customer: tc.customer, AmountCents: 1234}
			got, err := ExportString([]Order{order})
			if err != nil {
				t.Fatalf("ExportString: %v", err)
			}
			want := "id,customer,amount\n" + tc.wantLine + "\n"
			if got != want {
				t.Fatalf("field not RFC 4180 escaped\n got: %q\nwant: %q", got, want)
			}

			records, err := csv.NewReader(strings.NewReader(got)).ReadAll()
			if err != nil {
				t.Fatalf("output is not valid CSV: %v", err)
			}
			wantRecords := [][]string{{"id", "customer", "amount"}, {"7", tc.customer, "12.34"}}
			if !reflect.DeepEqual(records, wantRecords) {
				t.Fatalf("round-trip mismatch\n got: %q\nwant: %q", records, wantRecords)
			}
		})
	}
}
