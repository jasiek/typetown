package tz

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func loadZone(t *testing.T, name string) *Zone {
	t.Helper()
	src, err := OpenSource("")
	if err != nil {
		t.Fatalf("OpenSource: %v", err)
	}
	defer src.Close()
	raw, err := src.Load(name)
	if err != nil {
		t.Fatalf("Load(%q): %v", name, err)
	}
	z, err := Parse(name, raw)
	if err != nil {
		t.Fatalf("Parse(%q): %v", name, err)
	}
	return z
}

func TestToLocalAndToUTCNorthernHemisphere(t *testing.T) {
	ny := loadZone(t, "America/New_York")

	// Winter (EST, UTC-5)
	utcWinter := time.Date(2025, 1, 15, 18, 30, 45, 123456789, time.UTC)
	locWinter := ny.ToLocal(utcWinter)
	if locWinter.Year() != 2025 || locWinter.Month() != 1 || locWinter.Day() != 15 ||
		locWinter.Hour() != 13 || locWinter.Minute() != 30 || locWinter.Second() != 45 ||
		locWinter.Nanosecond() != 123456789 {
		t.Fatalf("winter ToLocal = %v", locWinter)
	}
	if abbr, off := locWinter.Zone(); abbr != "EST" || off != -5*3600 || locWinter.IsDST() {
		t.Errorf("winter Zone = (%q, %d, isDST=%v), want (EST, -18000, false)", abbr, off, locWinter.IsDST())
	}
	backWinter, err := ny.ToUTC(locWinter, DSTStrict)
	if err != nil || !backWinter.Equal(utcWinter) || backWinter.Location() != time.UTC {
		t.Errorf("winter round-trip = (%v, %v), want %v", backWinter, err, utcWinter)
	}

	// Summer (EDT, UTC-4)
	utcSummer := time.Date(2025, 7, 15, 18, 30, 0, 0, time.UTC)
	locSummer := ny.ToLocal(utcSummer)
	if locSummer.Hour() != 14 || locSummer.Minute() != 30 {
		t.Fatalf("summer ToLocal = %v", locSummer)
	}
	if abbr, off := locSummer.Zone(); abbr != "EDT" || off != -4*3600 || !locSummer.IsDST() {
		t.Errorf("summer Zone = (%q, %d, isDST=%v), want (EDT, -14400, true)", abbr, off, locSummer.IsDST())
	}
	// Passing a wall-clock time tagged with UTC location ignores the tag and
	// interprets the wall-clock fields in America/New_York.
	wallSummer := time.Date(2025, 7, 15, 14, 30, 0, 0, time.UTC)
	backSummer, err := ny.ToUTC(wallSummer, DSTStrict)
	if err != nil || !backSummer.Equal(utcSummer) {
		t.Errorf("summer ToUTC = (%v, %v), want %v", backSummer, err, utcSummer)
	}
}

func TestToUTCSpringForwardGap(t *testing.T) {
	ny := loadZone(t, "America/New_York")

	// 2025-03-09 02:30:00 never existed in America/New_York (clocks jumped 02:00 EST -> 03:00 EDT).
	gapWall := time.Date(2025, 3, 9, 2, 30, 15, 500, time.UTC)

	_, err := ny.ToUTC(gapWall, DSTStrict)
	if !errors.Is(err, ErrNonExistentTime) {
		t.Fatalf("DSTStrict err = %v, want ErrNonExistentTime", err)
	}
	var gapErr *NonExistentTimeError
	if !errors.As(err, &gapErr) {
		t.Fatalf("err does not unwrap to *NonExistentTimeError: %T", err)
	}
	if gapErr.Gap != time.Hour {
		t.Errorf("Gap = %v, want 1h", gapErr.Gap)
	}
	wantTransition := time.Date(2025, 3, 9, 7, 0, 0, 0, time.UTC)
	if !gapErr.Transition.Equal(wantTransition) {
		t.Errorf("Transition = %v, want %v", gapErr.Transition, wantTransition)
	}
	wantAdjusted := time.Date(2025, 3, 9, 7, 30, 15, 500, time.UTC) // 03:30:15 EDT
	if !gapErr.Adjusted.Equal(wantAdjusted) {
		t.Errorf("Adjusted = %v, want %v", gapErr.Adjusted, wantAdjusted)
	}

	for _, policy := range []DSTPolicy{DSTEarlier, DSTLater} {
		got, err := ny.ToUTC(gapWall, policy)
		if err != nil {
			t.Errorf("policy %d err = %v", policy, err)
		}
		if !got.Equal(wantAdjusted) {
			t.Errorf("policy %d = %v, want %v", policy, got, wantAdjusted)
		}
	}
}

func TestToUTCFallBackAmbiguous(t *testing.T) {
	ny := loadZone(t, "America/New_York")

	// 2025-11-02 01:30:00 happened twice in America/New_York:
	//   05:30:00 UTC (EDT, UTC-4) and 06:30:00 UTC (EST, UTC-5).
	foldWall := time.Date(2025, 11, 2, 1, 30, 0, 999, time.UTC)
	wantEarlier := time.Date(2025, 11, 2, 5, 30, 0, 999, time.UTC)
	wantLater := time.Date(2025, 11, 2, 6, 30, 0, 999, time.UTC)

	_, err := ny.ToUTC(foldWall, DSTStrict)
	if !errors.Is(err, ErrAmbiguousTime) {
		t.Fatalf("DSTStrict err = %v, want ErrAmbiguousTime", err)
	}
	var ambErr *AmbiguousTimeError
	if !errors.As(err, &ambErr) {
		t.Fatalf("err does not unwrap to *AmbiguousTimeError: %T", err)
	}
	if !ambErr.Earlier.Equal(wantEarlier) || !ambErr.Later.Equal(wantLater) {
		t.Errorf("ambiguous = (%v, %v), want (%v, %v)", ambErr.Earlier, ambErr.Later, wantEarlier, wantLater)
	}

	gotEarlier, err := ny.ToUTC(foldWall, DSTEarlier)
	if err != nil || !gotEarlier.Equal(wantEarlier) {
		t.Errorf("DSTEarlier = (%v, %v), want %v", gotEarlier, err, wantEarlier)
	}
	gotLater, err := ny.ToUTC(foldWall, DSTLater)
	if err != nil || !gotLater.Equal(wantLater) {
		t.Errorf("DSTLater = (%v, %v), want %v", gotLater, err, wantLater)
	}
}

func TestFuturePOSIXRules(t *testing.T) {
	// Year 2075 is well past TZif's explicit 2037/2038 transitions and relies on
	// the POSIX TZ footer.
	ny := loadZone(t, "America/New_York")
	// 2075-03-01 is Friday -> 1st Sun is Mar 3, 2nd Sun is Mar 10.
	gap2075 := time.Date(2075, 3, 10, 2, 15, 0, 0, time.UTC)
	if gap2075.Weekday() != time.Sunday {
		t.Fatalf("test setup: %s is %s, not Sunday", gap2075, gap2075.Weekday())
	}
	if _, err := ny.ToUTC(gap2075, DSTStrict); !errors.Is(err, ErrNonExistentTime) {
		t.Errorf("NY 2075 spring gap err = %v, want ErrNonExistentTime", err)
	}
	// 2075-11-01 is Friday -> 1st Sun is Nov 3.
	fold2075 := time.Date(2075, 11, 3, 1, 45, 0, 0, time.UTC)
	if fold2075.Weekday() != time.Sunday {
		t.Fatalf("test setup: %s is %s, not Sunday", fold2075, fold2075.Weekday())
	}
	if _, err := ny.ToUTC(fold2075, DSTStrict); !errors.Is(err, ErrAmbiguousTime) {
		t.Errorf("NY 2075 fall fold err = %v, want ErrAmbiguousTime", err)
	}

	// Southern Hemisphere across a year boundary (2074-12-31 / 2075-01-01).
	syd := loadZone(t, "Australia/Sydney")
	newYearWall := time.Date(2075, 1, 1, 0, 30, 0, 0, time.UTC)
	got, err := syd.ToUTC(newYearWall, DSTStrict)
	if err != nil {
		t.Fatalf("Sydney 2075-01-01 ToUTC: %v", err)
	}
	want := time.Date(2074, 12, 31, 13, 30, 0, 0, time.UTC) // AEDT = UTC+11
	if !got.Equal(want) {
		t.Errorf("Sydney 2075-01-01 ToUTC = %v, want %v", got, want)
	}
	// First Sunday of April 2075: Apr 1 is Monday -> 1st Sun is Apr 7 (02:30 AEDT/AEST is ambiguous).
	sydFold := time.Date(2075, 4, 7, 2, 30, 0, 0, time.UTC)
	if sydFold.Weekday() != time.Sunday {
		t.Fatalf("test setup: %s is %s, not Sunday", sydFold, sydFold.Weekday())
	}
	if _, err := syd.ToUTC(sydFold, DSTStrict); !errors.Is(err, ErrAmbiguousTime) {
		t.Errorf("Sydney 2075 Apr fold err = %v, want ErrAmbiguousTime", err)
	}
	// First Sunday of October 2075: Oct 1 is Tuesday -> 1st Sun is Oct 6 (02:30 skipped).
	sydGap := time.Date(2075, 10, 6, 2, 30, 0, 0, time.UTC)
	if sydGap.Weekday() != time.Sunday {
		t.Fatalf("test setup: %s is %s, not Sunday", sydGap, sydGap.Weekday())
	}
	if _, err := syd.ToUTC(sydGap, DSTStrict); !errors.Is(err, ErrNonExistentTime) {
		t.Errorf("Sydney 2075 Oct gap err = %v, want ErrNonExistentTime", err)
	}
}

func TestSpecialZones(t *testing.T) {
	t.Run("negative DST in Europe/Dublin", func(t *testing.T) {
		dub := loadZone(t, "Europe/Dublin")
		// Summer 2025: IST (UTC+1)
		summer, err := dub.ToUTC(time.Date(2025, 7, 1, 12, 0, 0, 0, time.UTC), DSTStrict)
		if err != nil || !summer.Equal(time.Date(2025, 7, 1, 11, 0, 0, 0, time.UTC)) {
			t.Errorf("Dublin summer = (%v, %v)", summer, err)
		}
		// Winter 2025: GMT (UTC+0)
		winter, err := dub.ToUTC(time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC), DSTStrict)
		if err != nil || !winter.Equal(time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)) {
			t.Errorf("Dublin winter = (%v, %v)", winter, err)
		}
		// Spring forward: last Sunday of March 2025 = Mar 30, 01:30 skipped.
		if _, err := dub.ToUTC(time.Date(2025, 3, 30, 1, 30, 0, 0, time.UTC), DSTStrict); !errors.Is(err, ErrNonExistentTime) {
			t.Errorf("Dublin spring gap = %v, want ErrNonExistentTime", err)
		}
		// Fall back: last Sunday of October 2025 = Oct 26, 01:30 ambiguous.
		if _, err := dub.ToUTC(time.Date(2025, 10, 26, 1, 30, 0, 0, time.UTC), DSTStrict); !errors.Is(err, ErrAmbiguousTime) {
			t.Errorf("Dublin fall fold = %v, want ErrAmbiguousTime", err)
		}
	})

	t.Run("30-minute DST in Australia/Lord_Howe", func(t *testing.T) {
		lh := loadZone(t, "Australia/Lord_Howe")
		// 2025-10-05 02:15 skipped by 30m jump (UTC+10:30 -> UTC+11:00).
		_, err := lh.ToUTC(time.Date(2025, 10, 5, 2, 15, 0, 0, time.UTC), DSTStrict)
		var gapErr *NonExistentTimeError
		if !errors.As(err, &gapErr) {
			t.Fatalf("Lord Howe gap err = %v, want *NonExistentTimeError", err)
		}
		if gapErr.Gap != 30*time.Minute {
			t.Errorf("Lord Howe gap = %v, want 30m", gapErr.Gap)
		}
	})

	t.Run("24-hour date-line jump in Pacific/Apia", func(t *testing.T) {
		apia := loadZone(t, "Pacific/Apia")
		// Samoa skipped Friday 2011-12-30 entirely when moving west of the date line.
		_, err := apia.ToUTC(time.Date(2011, 12, 30, 12, 0, 0, 0, time.UTC), DSTStrict)
		var gapErr *NonExistentTimeError
		if !errors.As(err, &gapErr) {
			t.Fatalf("Apia 2011-12-30 err = %v, want *NonExistentTimeError", err)
		}
		if gapErr.Gap != 24*time.Hour {
			t.Errorf("Apia gap = %v, want 24h", gapErr.Gap)
		}
	})

	t.Run("fixed-offset and fractional zones", func(t *testing.T) {
		ktm := loadZone(t, "Asia/Kathmandu") // UTC+5:45, no DST
		got, err := ktm.ToUTC(time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC), DSTStrict)
		want := time.Date(2025, 6, 1, 6, 15, 0, 0, time.UTC)
		if err != nil || !got.Equal(want) {
			t.Errorf("Kathmandu = (%v, %v), want %v", got, err, want)
		}
		utc := loadZone(t, "UTC")
		now := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
		got, err = utc.ToUTC(now, DSTStrict)
		if err != nil || !got.Equal(now) {
			t.Errorf("UTC = (%v, %v), want %v", got, err, now)
		}
	})
}

// TestMatchesStdlibAllZones parses every zone in Go's bundled zoneinfo.zip and
// verifies our TZif + POSIX evaluator agrees with time.LoadLocationFromTZData
// across historical, current, and future dates.
func TestMatchesStdlibAllZones(t *testing.T) {
	zipPath := filepath.Join(runtime.GOROOT(), "lib", "time", "zoneinfo.zip")
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Skipf("zoneinfo.zip not available at %s: %v", zipPath, err)
	}
	defer zr.Close()

	src, err := OpenSource(zipPath)
	if err != nil {
		t.Fatalf("OpenSource(%s): %v", zipPath, err)
	}
	defer src.Close()

	probes := []time.Time{
		time.Date(1920, 1, 15, 12, 0, 0, 0, time.UTC),
		time.Date(1970, 7, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2000, 3, 28, 3, 0, 0, 0, time.UTC),
		time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC),
		time.Date(2025, 7, 15, 12, 0, 0, 0, time.UTC),
		time.Date(2050, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2050, 7, 1, 12, 0, 0, 0, time.UTC),
		time.Date(2085, 3, 25, 1, 0, 0, 0, time.UTC),
		time.Date(2085, 10, 28, 1, 0, 0, 0, time.UTC),
	}

	checked := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		raw, err := src.Load(f.Name)
		if err != nil {
			t.Fatalf("Load(%q): %v", f.Name, err)
		}
		z, err := Parse(f.Name, raw)
		if err != nil {
			t.Fatalf("Parse(%q): %v", f.Name, err)
		}
		loc := z.Location()
		for _, p := range probes {
			gotName, gotOff, gotDST := z.OffsetAt(p)
			inLoc := p.In(loc)
			wantName, wantOff := inLoc.Zone()
			wantDST := inLoc.IsDST()
			if gotName != wantName || gotOff != wantOff || gotDST != wantDST {
				t.Errorf("%s at %s: got (%q, %d, isDST=%v), stdlib (%q, %d, isDST=%v)",
					f.Name, p.Format(time.RFC3339), gotName, gotOff, gotDST, wantName, wantOff, wantDST)
			}
		}
		checked++
	}
	if checked < 400 {
		t.Fatalf("checked only %d zones, expected >= 400", checked)
	}
}

func TestSourceValidation(t *testing.T) {
	src, err := OpenSource("")
	if err != nil {
		t.Fatalf("OpenSource: %v", err)
	}
	defer src.Close()

	for _, bad := range []string{"", "/etc/passwd", "../etc/passwd", "Europe/../UTC", "Europe\\London"} {
		if _, err := src.Load(bad); err == nil {
			t.Errorf("Load(%q) succeeded, want error", bad)
		}
	}
}

// buildSyntheticTZif constructs a minimal TZif v2/v3/v4 binary with zero
// transitions, one local time type, optional leap records, and an optional
// POSIX footer.
func buildSyntheticTZif(ver byte, leapcnt uint32, footer string) []byte {
	writeBlock := func(v byte, is64 bool, leaps uint32) []byte {
		var hdr [tzifHeaderLen]byte
		copy(hdr[0:4], tzifMagic)
		hdr[4] = v
		binary.BigEndian.PutUint32(hdr[28:32], leaps) // leapcnt
		binary.BigEndian.PutUint32(hdr[36:40], 1)     // typecnt = 1
		binary.BigEndian.PutUint32(hdr[40:44], 4)     // charcnt = 4 ("STD\0")
		var out []byte
		out = append(out, hdr[:]...)
		// 1 ttinfo: offset 0, isDST 0, desigIdx 0
		out = append(out, 0, 0, 0, 0, 0, 0)
		// abbrev
		out = append(out, 'S', 'T', 'D', 0)
		// leap records (8 bytes in v1, 12 bytes in v2+)
		leapSize := 8
		if is64 {
			leapSize = 12
		}
		out = append(out, make([]byte, int(leaps)*leapSize)...)
		return out
	}

	var b []byte
	b = append(b, writeBlock(ver, false, leapcnt)...)
	if ver != 0 {
		b = append(b, writeBlock(ver, true, leapcnt)...)
		b = append(b, '\n')
		b = append(b, footer...)
		b = append(b, '\n')
	}
	return b
}

func TestPOSIXTransitionNearNewYear(t *testing.T) {
	// STD-2DST,J1/0,J182/0: standard offset is UTC+2, DST is UTC+3.
	// J1/0 in UTC+2 occurs on Dec 31 22:00 UTC of the previous UTC year, jumping
	// local clocks from 2025-01-01 00:00 STD to 2025-01-01 01:00 DST.
	raw := buildSyntheticTZif('2', 0, "STD-2DST,J1/0,J182/0")
	z, err := Parse("Test/NewYear", raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	// 2025-01-01 01:30 local occurs ONCE at 2024-12-31 22:30 UTC (must not be ambiguous).
	got, err := z.ToUTC(time.Date(2025, 1, 1, 1, 30, 0, 0, time.UTC), DSTStrict)
	want := time.Date(2024, 12, 31, 22, 30, 0, 0, time.UTC)
	if err != nil || !got.Equal(want) {
		t.Errorf("2025-01-01 01:30 local = (%v, %v), want %v", got, err, want)
	}

	// 2025-01-01 00:30 local falls inside the spring-forward gap.
	if _, err := z.ToUTC(time.Date(2025, 1, 1, 0, 30, 0, 0, time.UTC), DSTStrict); !errors.Is(err, ErrNonExistentTime) {
		t.Errorf("2025-01-01 00:30 local err = %v, want ErrNonExistentTime", err)
	}

	// 2024-12-31 23:30 local occurs once at 2024-12-31 21:30 UTC.
	got, err = z.ToUTC(time.Date(2024, 12, 31, 23, 30, 0, 0, time.UTC), DSTStrict)
	want = time.Date(2024, 12, 31, 21, 30, 0, 0, time.UTC)
	if err != nil || !got.Equal(want) {
		t.Errorf("2024-12-31 23:30 local = (%v, %v), want %v", got, err, want)
	}
}

func TestParseRejectsV4AndLeapSeconds(t *testing.T) {
	v4 := buildSyntheticTZif('4', 0, "UTC0")
	if _, err := Parse("Test/V4", v4); err == nil || !strings.Contains(err.Error(), "unsupported TZif version") {
		t.Errorf("v4 Parse err = %v, want unsupported TZif version", err)
	}

	right := buildSyntheticTZif('2', 1, "UTC0")
	if _, err := Parse("Test/Right", right); err == nil || !strings.Contains(err.Error(), "leap-second") {
		t.Errorf("leap-second Parse err = %v, want leap-second error", err)
	}
}
