package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestXLSXRoundTrip(t *testing.T) {
	sheets := []xlsxSheet{
		{Name: "Detail", HeaderRow: 2, FilterTo: 4, Widths: []float64{10, 12, 12},
			Rows: [][]xc{
				{xs("Report <&> \"title\"", xsTitle)},
				{xs("CPT", xsHeader), xs("Paid", xsHeader), xs("Var %", xsHeader)},
				{xs("99213", xsText), xm(8500, xsMoney), xp(-1500, xsPercent)},
				{xs("José Müller", xsText), xm(-1, xsMoney), xp(5, xsPercent)},
				nil,
				{xs("Total", xsBoldText), xm(8499, xsBoldMoney)},
			}},
		{Name: "By Payer/Plan: [x]", Rows: [][]xc{{xs("a", 0)}}},
	}
	var buf bytes.Buffer
	if err := writeXLSX(&buf, sheets, "Test"); err != nil {
		t.Fatal(err)
	}
	// Every XML part must be well-formed, or Excel refuses the whole file.
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		d := xml.NewDecoder(bytes.NewReader(data))
		for {
			if _, err := d.Token(); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s is not well-formed XML: %v", f.Name, err)
			}
		}
		if f.Name == "xl/workbook.xml" && !strings.Contains(string(data), "_xlnm.Print_Titles") {
			t.Error("print titles missing")
		}
		if f.Name == "xl/worksheets/sheet1.xml" {
			s := string(data)
			for _, want := range []string{`state="frozen"`, `<autoFilter ref="A2:C4"/>`, `orientation="landscape"`, `fitToWidth="1"`, "&amp;P of &amp;N", "<v>-0.1500</v>", "<v>85.00</v>"} {
				if !strings.Contains(s, want) {
					t.Errorf("sheet1 lacks %s", want)
				}
			}
		}
	}
	rows, err := readXLSXFirstSheet(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if rows[0][0] != `Report <&> "title"` || rows[2][0] != "99213" || rows[2][1] != "85" || rows[3][0] != "José Müller" || rows[3][1] != "-0.01" {
		t.Fatalf("read back %q", rows)
	}
	if len(rows) != 6 || len(rows[4]) != 0 {
		t.Fatalf("row layout %d %q", len(rows), rows)
	}
}

func TestTidyXLSXNumber(t *testing.T) {
	for in, want := range map[string]string{"99.990000000000009": "99.99", "100": "100", "12.345": "12.345", "45292.0": "45292", "1.5": "1.5"} {
		if got := tidyXLSXNumber(in); got != want {
			t.Errorf("%s -> %s want %s", in, got, want)
		}
	}
}

func TestParseDateLoose(t *testing.T) {
	for in, want := range map[string]string{"2026-03-01": "2026-03-01", "3/1/2026": "2026-03-01", "03-01-2026": "2026-03-01",
		"45292": "2024-01-01", "45292.5": "2024-01-01", "2026-03-01T10:00:00Z": "2026-03-01"} {
		if got, ok := parseDateLoose(in); !ok || got != want {
			t.Errorf("%s -> %s,%v want %s", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "13/45/2026", "soon", "1/1/1800"} {
		if _, ok := parseDateLoose(bad); ok {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestRateValidationAndConflicts(t *testing.T) {
	yes := true
	in := rateInput{InsuranceID: "INS1", PlanName: "  Gold   PPO ", CPT: "99213", RateType: "Fixed amount", Amount: "100", EffectiveStart: "1/1/2026", Active: &yes}
	rec, errs := in.normalize()
	if len(errs) > 0 || rec.Plan != "Gold PPO" || rec.AmountCents != 10000 || rec.Start != "2026-01-01" || rec.UnitBasis != "per_unit" {
		t.Fatalf("%+v %v", rec, errs)
	}
	bad := rateInput{CPT: "9921", Modifier: "2", RateType: "magic", Amount: "1.234", EffectiveStart: "2026-02-01", EffectiveEnd: "2026-01-01"}
	if _, errs := bad.normalize(); len(errs) < 5 {
		t.Fatalf("expected several errors, got %v", errs)
	}
	existing := []rateDef{{ID: "A", InsuranceID: "INS1", Plan: "gold ppo", CPT: "99213", Type: "fixed", AmountCents: 10000, UnitBasis: "per_unit", Start: "2026-01-01", Active: true}}
	if k, _ := rateConflict(rec.rateDef, existing, ""); k != "duplicate" {
		t.Errorf("same terms should be a duplicate, got %q", k)
	}
	rec.AmountCents = 11000
	if k, _ := rateConflict(rec.rateDef, existing, ""); k != "overlap" {
		t.Errorf("different amount, same dates should overlap, got %q", k)
	}
	if k, _ := rateConflict(rec.rateDef, existing, "A"); k != "" {
		t.Errorf("editing itself is not a conflict, got %q", k)
	}
	existing[0].End = "2025-12-31"
	existing[0].Start = "2025-01-01"
	if k, _ := rateConflict(rec.rateDef, existing, ""); k != "" {
		t.Errorf("back-to-back ranges do not overlap, got %q", k)
	}
	rec.Modifier = "25"
	existing[0].End = ""
	if k, _ := rateConflict(rec.rateDef, existing, ""); k != "" {
		t.Errorf("a different modifier is a different rate, got %q", k)
	}
}

func TestCSVSafe(t *testing.T) {
	for in, want := range map[string]string{"=SUM(A1)": "'=SUM(A1)", "-15.00": "-15.00", "@x": "'@x", "Plain": "Plain", "+1": "+1", "-cmd": "'-cmd"} {
		if got := csvSafe(in); got != want {
			t.Errorf("%q -> %q want %q", in, got, want)
		}
	}
}
