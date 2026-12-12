package index

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jasiek/typetown/internal/geonames"
	"github.com/jasiek/typetown/internal/tz"
)

func dumpRowTZ(id, name, lat, lon, fcode, cc, admin1, pop, tzName string) string {
	cols := make([]string, 19)
	cols[0], cols[1], cols[2] = id, name, name
	cols[4], cols[5] = lat, lon
	cols[6], cols[7] = "P", fcode
	cols[8], cols[10] = cc, admin1
	cols[14] = pop
	cols[17] = tzName
	return strings.Join(cols, "\t")
}

func buildTZFixture(t *testing.T, noTZ bool) string {
	t.Helper()
	dir := t.TempDir()

	rows := []string{
		dumpRowTZ("1", "London", "51.50853", "-0.12574", "PPLC", "GB", "ENG", "8961989", "Europe/London"),
		dumpRowTZ("2", "New York", "40.71427", "-74.00597", "PPL", "US", "NY", "8804190", "America/New_York"),
		dumpRowTZ("3", "Boston", "42.35843", "-71.05977", "PPLA", "US", "MA", "675647", "America/New_York"),
		dumpRowTZ("4", "Sydney", "-33.86785", "151.20732", "PPLA", "AU", "02", "4627345", "Australia/Sydney"),
		dumpRowTZ("5", "Nowhere", "0.0", "0.0", "PPL", "GB", "ENG", "100", ""),
	}
	dumpPath := filepath.Join(dir, "allCountries.zip")
	writeZip(t, dumpPath, "allCountries.txt", strings.Join(rows, "\n")+"\n")

	admin1Path := filepath.Join(dir, "admin1CodesASCII.txt")
	if err := os.WriteFile(admin1Path, []byte("GB.ENG\tEngland\tEngland\t1\nUS.NY\tNew York\tNew York\t2\nUS.MA\tMassachusetts\tMassachusetts\t3\nAU.02\tNew South Wales\tNew South Wales\t4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	countryPath := filepath.Join(dir, "countryInfo.txt")
	if err := os.WriteFile(countryPath, []byte("#ISO\tISO3\tISO-Numeric\tfips\tCountry\nGB\tGBR\t826\tUK\tUnited Kingdom\nUS\tUSA\t840\tUS\tUnited States\nAU\tAUS\t036\tAU\tAustralia\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "index")
	if _, err := Build(BuildOptions{
		DumpPath:    dumpPath,
		Admin1Path:  admin1Path,
		CountryPath: countryPath,
		OutDir:      out,
		NoTimezones: noTZ,
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	return out
}

func TestTimezonesBuildAndRead(t *testing.T) {
	dir := buildTZFixture(t, false)

	for _, noMmap := range []bool{false, true} {
		name := "mmap"
		if noMmap {
			name = "heap"
		}
		t.Run(name, func(t *testing.T) {
			ix, err := OpenWith(dir, OpenOptions{NoMmap: noMmap})
			if err != nil {
				t.Fatalf("OpenWith: %v", err)
			}
			defer ix.Close()

			if !ix.HasTimezones() {
				t.Fatal("HasTimezones() = false, want true")
			}
			wantZones := []string{"America/New_York", "Australia/Sydney", "Europe/London"}
			if got := ix.Timezones(); !slices.Equal(got, wantZones) {
				t.Errorf("Timezones() = %v, want %v", got, wantZones)
			}

			cases := []struct {
				q      string
				wantTZ string
			}{
				{"london", "Europe/London"},
				{"new york", "America/New_York"},
				{"boston", "America/New_York"},
				{"sydney", "Australia/Sydney"},
				{"nowhere", ""},
			}
			for _, tc := range cases {
				res, err := ix.Search(tc.q, SearchOptions{Limit: 1})
				if err != nil {
					t.Fatalf("Search(%q): %v", tc.q, err)
				}
				if len(res) == 0 {
					t.Fatalf("Search(%q) returned no results", tc.q)
				}
				if res[0].Timezone != tc.wantTZ {
					t.Errorf("Search(%q).Timezone = %q, want %q", tc.q, res[0].Timezone, tc.wantTZ)
				}
			}

			// Verify conversions work using the embedded TZif data.
			utc := time.Date(2025, 7, 1, 12, 0, 0, 0, time.UTC)
			locTime, err := ix.ToLocal("Europe/London", utc)
			if err != nil {
				t.Fatalf("ToLocal: %v", err)
			}
			if locTime.Hour() != 13 {
				t.Errorf("London summer hour = %d, want 13", locTime.Hour())
			}
			back, err := ix.ToUTC("Europe/London", locTime, tz.DSTStrict)
			if err != nil || !back.Equal(utc) {
				t.Errorf("ToUTC round-trip = (%v, %v), want %v", back, err, utc)
			}

			if _, err := ix.ToLocal("Mars/Olympus", utc); !errors.Is(err, tz.ErrUnknownTimezone) {
				t.Errorf("unknown timezone err = %v, want ErrUnknownTimezone", err)
			}
		})
	}
}

func TestTimezonesSpeculativeWhenAbsent(t *testing.T) {
	t.Run("built with NoTimezones", func(t *testing.T) {
		dir := buildTZFixture(t, true)
		if _, err := os.Stat(filepath.Join(dir, timezonesFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to not exist, got err=%v", timezonesFile, err)
		}
		assertNoTimezones(t, dir)
	})

	t.Run("timezones.bin removed after build", func(t *testing.T) {
		dir := buildTZFixture(t, false)
		if err := os.Remove(filepath.Join(dir, timezonesFile)); err != nil {
			t.Fatal(err)
		}
		assertNoTimezones(t, dir)
	})
}

func assertNoTimezones(t *testing.T, dir string) {
	t.Helper()
	for _, noMmap := range []bool{false, true} {
		ix, err := OpenWith(dir, OpenOptions{NoMmap: noMmap})
		if err != nil {
			t.Fatalf("OpenWith(noMmap=%v): %v", noMmap, err)
		}
		if ix.HasTimezones() {
			t.Errorf("HasTimezones() = true, want false")
		}
		if got := ix.Timezones(); got != nil {
			t.Errorf("Timezones() = %v, want nil", got)
		}
		res, err := ix.Search("london", SearchOptions{Limit: 1})
		if err != nil || len(res) == 0 {
			t.Fatalf("Search(london) = (%v, %v)", res, err)
		}
		if res[0].Timezone != "" {
			t.Errorf("Timezone = %q, want empty when aux file absent", res[0].Timezone)
		}
		if _, err := ix.Location("Europe/London"); !errors.Is(err, tz.ErrNoTimezones) {
			t.Errorf("Location err = %v, want ErrNoTimezones", err)
		}
		if _, err := ix.ToLocal("Europe/London", time.Now()); !errors.Is(err, tz.ErrNoTimezones) {
			t.Errorf("ToLocal err = %v, want ErrNoTimezones", err)
		}
		if _, err := ix.ToUTC("Europe/London", time.Now(), tz.DSTStrict); !errors.Is(err, tz.ErrNoTimezones) {
			t.Errorf("ToUTC err = %v, want ErrNoTimezones", err)
		}
		ix.Close()
	}
}

func TestTimezonesCorruptRejected(t *testing.T) {
	t.Run("bad magic", func(t *testing.T) {
		dir := buildTZFixture(t, false)
		p := filepath.Join(dir, timezonesFile)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		b[0] = 'X'
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil {
			t.Fatal("Open succeeded on corrupt magic, want error")
		}
	})

	t.Run("record count mismatch", func(t *testing.T) {
		dir := buildTZFixture(t, false)
		p := filepath.Join(dir, timezonesFile)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		binary.LittleEndian.PutUint32(b[8:12], 999)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil {
			t.Fatal("Open succeeded on mismatched record count, want error")
		}
	})
}

func TestTimezonesSafeAfterCloseAndConcurrent(t *testing.T) {
	dir := buildTZFixture(t, false)
	ix, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Hammer lazy zone loading and search concurrently under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			zones := []string{"Europe/London", "America/New_York", "Australia/Sydney"}
			z := zones[i%len(zones)]
			for n := 0; n < 10; n++ {
				if _, err := ix.Search("london", SearchOptions{Limit: 2}); err != nil {
					errs <- err
					return
				}
				lt, err := ix.ToLocal(z, time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC))
				if err != nil {
					errs <- err
					return
				}
				if _, err := ix.ToUTC(z, lt, tz.DSTStrict); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	loc, err := ix.Location("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	res, err := ix.Search("new york", SearchOptions{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	tzName := res[0].Timezone

	// Close unmaps timezones.bin; retained Location and Timezone string must remain valid.
	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}
	if tzName != "America/New_York" {
		t.Errorf("tzName after Close = %q", tzName)
	}
	got := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC).In(loc)
	if got.Hour() != 7 {
		t.Errorf("Location after Close gave hour %d, want 7", got.Hour())
	}
}

func TestRebuildNoTimezonesRemovesStaleFile(t *testing.T) {
	dir := t.TempDir()
	rows := []string{
		dumpRowTZ("1", "London", "51.50853", "-0.12574", "PPLC", "GB", "ENG", "8961989", "Europe/London"),
		dumpRowTZ("2", "New York", "40.71427", "-74.00597", "PPL", "US", "NY", "8804190", "America/New_York"),
	}
	dumpPath := filepath.Join(dir, "allCountries.zip")
	writeZip(t, dumpPath, "allCountries.txt", strings.Join(rows, "\n")+"\n")
	admin1Path := filepath.Join(dir, "admin1CodesASCII.txt")
	if err := os.WriteFile(admin1Path, []byte("GB.ENG\tEngland\tEngland\t1\nUS.NY\tNew York\tNew York\t2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	countryPath := filepath.Join(dir, "countryInfo.txt")
	if err := os.WriteFile(countryPath, []byte("#ISO\tISO3\tISO-Numeric\tfips\tCountry\nGB\tGBR\t826\tUK\tUnited Kingdom\nUS\tUSA\t840\tUS\tUnited States\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "index")
	// First build with timezones enabled.
	if _, err := Build(BuildOptions{
		DumpPath: dumpPath, Admin1Path: admin1Path, CountryPath: countryPath, OutDir: out,
	}); err != nil {
		t.Fatalf("first Build: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, timezonesFile)); err != nil {
		t.Fatalf("expected %s after first build: %v", timezonesFile, err)
	}

	// Rebuild into the same directory with NoTimezones and a different record count.
	if _, err := Build(BuildOptions{
		DumpPath: dumpPath, Admin1Path: admin1Path, CountryPath: countryPath, OutDir: out,
		Filter:      geonames.Filter{Countries: map[string]bool{"GB": true}},
		NoTimezones: true,
	}); err != nil {
		t.Fatalf("second Build: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, timezonesFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale %s still exists after NoTimezones rebuild (err=%v)", timezonesFile, err)
	}
	ix, err := Open(out)
	if err != nil {
		t.Fatalf("Open after NoTimezones rebuild: %v", err)
	}
	defer ix.Close()
	if ix.HasTimezones() {
		t.Error("HasTimezones() = true after NoTimezones rebuild, want false")
	}
}

func TestOpenTZStoreRejectsOverflowSpans(t *testing.T) {
	buf := make([]byte, tzHeaderSize+tzZoneEntrySize+4)
	copy(buf[0:4], tzMagic)
	binary.LittleEndian.PutUint16(buf[4:6], tzFormatVersion)
	binary.LittleEndian.PutUint32(buf[8:12], 0)                             // recordCount
	binary.LittleEndian.PutUint32(buf[12:16], 1)                            // zoneCount
	binary.LittleEndian.PutUint32(buf[16:20], tzHeaderSize)                 // recArrayOff
	binary.LittleEndian.PutUint32(buf[20:24], tzHeaderSize)                 // zoneTableOff
	binary.LittleEndian.PutUint32(buf[24:28], tzHeaderSize+tzZoneEntrySize) // blobOff

	ent := buf[tzHeaderSize : tzHeaderSize+tzZoneEntrySize]
	binary.LittleEndian.PutUint32(ent[0:4], 0xFFFFFFFF) // nameOff
	binary.LittleEndian.PutUint32(ent[4:8], 2)          // nameLen (would wrap uint32)
	binary.LittleEndian.PutUint32(ent[8:12], tzHeaderSize+tzZoneEntrySize)
	binary.LittleEndian.PutUint32(ent[12:16], 4)

	if _, err := openTZStore(buf, 0); err == nil {
		t.Fatal("openTZStore accepted wrapping uint32 span, want error")
	}
}
