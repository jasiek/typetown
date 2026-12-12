package geonames

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadDumpTimezone(t *testing.T) {
	row := func(id, name, cc, tz string) string {
		cols := make([]string, numColumns)
		cols[colID] = id
		cols[colName] = name
		cols[colASCIIName] = name
		cols[colLat] = "51.50853"
		cols[colLon] = "-0.12574"
		cols[colFeatureClass] = "P"
		cols[colFeatureCode] = "PPLC"
		cols[colCountry] = cc
		cols[colPopulation] = "1000"
		cols[colTimezone] = tz
		return strings.Join(cols, "\t")
	}

	content := strings.Join([]string{
		row("2643743", "London", "GB", "Europe/London"),
		row("1", "Nowhere", "XX", ""),
	}, "\n") + "\n"

	zipPath := filepath.Join(t.TempDir(), "allCountries.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("allCountries.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var got []Record
	err = ReadDump(zipPath, Filter{}, func(r *Record) error {
		got = append(got, *r)
		return nil
	})
	if err != nil {
		t.Fatalf("ReadDump: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d records, want 2", len(got))
	}
	if got[0].Timezone != "Europe/London" {
		t.Errorf("record 0 Timezone = %q, want %q", got[0].Timezone, "Europe/London")
	}
	if got[1].Timezone != "" {
		t.Errorf("record 1 Timezone = %q, want empty", got[1].Timezone)
	}
}
