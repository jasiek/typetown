// Package tz parses IANA TZif timezone files, evaluates historical and future
// (POSIX TZ) summer time rules, and converts between UTC and local wall-clock
// time with explicit handling of DST gaps and ambiguities.
package tz

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	tzifMagic     = "TZif"
	tzifHeaderLen = 44

	secondsPerMinute = 60
	secondsPerHour   = 3600
	secondsPerDay    = 86400
)

type zoneType struct {
	offset int32  // seconds east of UTC
	isDST  bool   // daylight saving (summer) time
	name   string // abbreviation, e.g. "GMT", "BST", "EST"
}

type transition struct {
	when  int64 // Unix timestamp in seconds
	index uint8 // index into Zone.types
}

type ruleKind uint8

const (
	ruleJulianNoLeap ruleKind = iota // Jn (1..365, never counts Feb 29)
	ruleJulianZero                   // n (0..365, counts Feb 29)
	ruleMonthWeekDay                 // Mm.w.d
)

type ruleDate struct {
	kind ruleKind
	day  int // Jn (1..365) or n (0..365)
	mon  int // 1..12
	week int // 1..5 (5 = last occurrence in month)
	wday int // 0=Sun..6=Sat
	sec  int // transition time of day in seconds (may be negative or >= 86400 in TZif v3)
}

type posixRule struct {
	stdName   string
	stdOffset int32 // seconds east of UTC
	hasDST    bool
	dstName   string
	dstOffset int32 // seconds east of UTC
	start     ruleDate
	end       ruleDate
}

// Zone holds the parsed TZif transition table, optional POSIX TZ footer rule,
// and standard-library *time.Location for one IANA timezone. It retains no
// references to the raw input byte slice.
type Zone struct {
	name      string
	types     []zoneType
	trans     []transition
	firstZone int
	posix     *posixRule
	loc       *time.Location
}

// Parse decodes raw RFC 8536 TZif (versions 1–3) bytes for the named timezone.
// The returned Zone copies all data it needs and is safe to retain after the
// backing byte slice is released or unmapped.
func Parse(name string, data []byte) (*Zone, error) {
	if len(data) < tzifHeaderLen || string(data[:4]) != tzifMagic {
		return nil, fmt.Errorf("tz %q: not a TZif file", name)
	}
	ver := data[4]
	if ver != 0 && ver != '2' && ver != '3' {
		return nil, fmt.Errorf("tz %q: unsupported TZif version %q (supported: 1, 2, 3)", name, ver)
	}

	is64 := false
	pos := 0
	if ver != 0 {
		// Version 2/3 files start with a 32-bit v1 block for backwards
		// compatibility, followed immediately by a 64-bit block and POSIX footer.
		v1End, err := skipBlock(data, false)
		if err != nil {
			return nil, fmt.Errorf("tz %q: v1 block: %w", name, err)
		}
		if v1End+tzifHeaderLen > len(data) || string(data[v1End:v1End+4]) != tzifMagic {
			return nil, fmt.Errorf("tz %q: missing v%c header", name, ver)
		}
		pos = v1End
		is64 = true
	}

	types, trans, rest, err := parseBlock(data[pos:], is64)
	if err != nil {
		return nil, fmt.Errorf("tz %q: %w", name, err)
	}

	var rule *posixRule
	if is64 && len(rest) > 0 {
		// Footer is enclosed in leading and trailing newlines: "\n<TZ>\n".
		if len(rest) < 2 || rest[0] != '\n' || rest[len(rest)-1] != '\n' {
			return nil, fmt.Errorf("tz %q: malformed TZif footer", name)
		}
		footer := string(rest[1 : len(rest)-1])
		if footer != "" {
			r, err := parsePOSIX(footer)
			if err != nil {
				return nil, fmt.Errorf("tz %q: POSIX footer %q: %w", name, footer, err)
			}
			rule = r
		}
	}

	loc, err := time.LoadLocationFromTZData(name, data)
	if err != nil {
		return nil, fmt.Errorf("tz %q: load location: %w", name, err)
	}

	z := &Zone{
		name:  name,
		types: types,
		trans: trans,
		posix: rule,
		loc:   loc,
	}
	z.firstZone = z.computeFirstZone()
	return z, nil
}

// Name returns the zone's IANA name (for example "Europe/London").
func (z *Zone) Name() string { return z.name }

// Location returns a *time.Location backed by the parsed TZif data.
func (z *Zone) Location() *time.Location { return z.loc }

type tzifCounts struct {
	isutcnt  uint32
	isstdcnt uint32
	leapcnt  uint32
	timecnt  uint32
	typecnt  uint32
	charcnt  uint32
}

func readCounts(b []byte) (tzifCounts, error) {
	if len(b) < tzifHeaderLen {
		return tzifCounts{}, fmt.Errorf("truncated header")
	}
	return tzifCounts{
		isutcnt:  binary.BigEndian.Uint32(b[20:24]),
		isstdcnt: binary.BigEndian.Uint32(b[24:28]),
		leapcnt:  binary.BigEndian.Uint32(b[28:32]),
		timecnt:  binary.BigEndian.Uint32(b[32:36]),
		typecnt:  binary.BigEndian.Uint32(b[36:40]),
		charcnt:  binary.BigEndian.Uint32(b[40:44]),
	}, nil
}

func skipBlock(b []byte, is64 bool) (int, error) {
	c, err := readCounts(b)
	if err != nil {
		return 0, err
	}
	timeSize := uint64(4)
	leapSize := uint64(8)
	if is64 {
		timeSize = 8
		leapSize = 12
	}
	total := uint64(tzifHeaderLen) +
		uint64(c.timecnt)*(timeSize+1) +
		uint64(c.typecnt)*6 +
		uint64(c.charcnt) +
		uint64(c.leapcnt)*leapSize +
		uint64(c.isstdcnt) +
		uint64(c.isutcnt)
	if total > uint64(len(b)) {
		return 0, fmt.Errorf("truncated block: need %d bytes, have %d", total, len(b))
	}
	return int(total), nil
}

func parseBlock(b []byte, is64 bool) ([]zoneType, []transition, []byte, error) {
	c, err := readCounts(b)
	if err != nil {
		return nil, nil, nil, err
	}
	if c.typecnt == 0 {
		return nil, nil, nil, fmt.Errorf("no local time types")
	}
	if c.leapcnt != 0 {
		return nil, nil, nil, fmt.Errorf("leap-second TZif files (leapcnt=%d) are not supported; use POSIX tzdata", c.leapcnt)
	}
	end, err := skipBlock(b, is64)
	if err != nil {
		return nil, nil, nil, err
	}

	pos := tzifHeaderLen
	timeSize := 4
	if is64 {
		timeSize = 8
	}
	txTimes := b[pos : pos+int(c.timecnt)*timeSize]
	pos += int(c.timecnt) * timeSize

	txIdx := b[pos : pos+int(c.timecnt)]
	pos += int(c.timecnt)

	typeBytes := b[pos : pos+int(c.typecnt)*6]
	pos += int(c.typecnt) * 6

	abbrev := b[pos : pos+int(c.charcnt)]

	types := make([]zoneType, c.typecnt)
	for i := range types {
		off := i * 6
		utoff := int32(binary.BigEndian.Uint32(typeBytes[off : off+4]))
		isDST := typeBytes[off+4] != 0
		desigIdx := int(typeBytes[off+5])
		if desigIdx >= len(abbrev) {
			return nil, nil, nil, fmt.Errorf("type %d abbreviation index %d out of range (%d)", i, desigIdx, len(abbrev))
		}
		abbr := abbrev[desigIdx:]
		if nul := bytes.IndexByte(abbr, 0); nul >= 0 {
			abbr = abbr[:nul]
		}
		types[i] = zoneType{
			offset: utoff,
			isDST:  isDST,
			name:   string(abbr), // copies out of backing slice
		}
	}

	trans := make([]transition, c.timecnt)
	for i := range trans {
		var when int64
		if is64 {
			when = int64(binary.BigEndian.Uint64(txTimes[i*8 : i*8+8]))
		} else {
			when = int64(int32(binary.BigEndian.Uint32(txTimes[i*4 : i*4+4])))
		}
		idx := txIdx[i]
		if int(idx) >= len(types) {
			return nil, nil, nil, fmt.Errorf("transition %d type index %d out of range (%d)", i, idx, len(types))
		}
		trans[i] = transition{when: when, index: idx}
	}

	return types, trans, b[end:], nil
}

// computeFirstZone chooses the local time type for timestamps before the first
// transition, following the reference tzcode localtime.c rules (RFC 8536 §3.2).
func (z *Zone) computeFirstZone() int {
	firstUsed := false
	for _, tx := range z.trans {
		if tx.index == 0 {
			firstUsed = true
			break
		}
	}
	if !firstUsed {
		return 0
	}
	if len(z.trans) > 0 && z.types[z.trans[0].index].isDST {
		for zi := int(z.trans[0].index) - 1; zi >= 0; zi-- {
			if !z.types[zi].isDST {
				return zi
			}
		}
	}
	for zi := range z.types {
		if !z.types[zi].isDST {
			return zi
		}
	}
	return 0
}

// parsePOSIX parses a TZif v2/v3 POSIX TZ footer string:
// std offset[dst[offset][,start[/time],end[/time]]]
func parsePOSIX(s string) (*posixRule, error) {
	stdName, rest, ok := parsePOSIXName(s)
	if !ok {
		return nil, fmt.Errorf("bad standard zone name")
	}
	stdOff, rest, ok := parsePOSIXOffset(rest)
	if !ok {
		return nil, fmt.Errorf("bad standard offset")
	}
	// POSIX offsets are west of UTC; invert to seconds east of UTC.
	r := &posixRule{
		stdName:   stdName,
		stdOffset: int32(-stdOff),
	}
	if rest == "" {
		return r, nil
	}

	dstName, rest, ok := parsePOSIXName(rest)
	if !ok {
		return nil, fmt.Errorf("bad DST zone name")
	}
	r.hasDST = true
	r.dstName = dstName
	r.dstOffset = r.stdOffset + secondsPerHour // default 1h ahead of std

	if rest != "" && rest[0] != ',' {
		dstOff, next, ok := parsePOSIXOffset(rest)
		if !ok {
			return nil, fmt.Errorf("bad DST offset")
		}
		r.dstOffset = int32(-dstOff)
		rest = next
	}

	if rest == "" {
		// Standard US fallback if no rules are supplied.
		r.start = ruleDate{kind: ruleMonthWeekDay, mon: 3, week: 2, wday: 0, sec: 2 * secondsPerHour}
		r.end = ruleDate{kind: ruleMonthWeekDay, mon: 11, week: 1, wday: 0, sec: 2 * secondsPerHour}
		return r, nil
	}
	if rest[0] != ',' {
		return nil, fmt.Errorf("expected ',' before start rule")
	}
	start, rest, ok := parsePOSIXRuleDate(rest[1:])
	if !ok || rest == "" || rest[0] != ',' {
		return nil, fmt.Errorf("bad start rule")
	}
	end, rest, ok := parsePOSIXRuleDate(rest[1:])
	if !ok || rest != "" {
		return nil, fmt.Errorf("bad end rule")
	}
	r.start = start
	r.end = end
	return r, nil
}

func parsePOSIXName(s string) (name, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '<' {
		i := strings.IndexByte(s[1:], '>')
		if i < 1 {
			return "", "", false
		}
		return s[1 : i+1], s[i+2:], true
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9', ',', '-', '+':
			if i < 3 {
				return "", "", false
			}
			return s[:i], s[i:], true
		}
	}
	if len(s) < 3 {
		return "", "", false
	}
	return s, "", true
}

func parsePOSIXOffset(s string) (sec int, rest string, ok bool) {
	if s == "" {
		return 0, "", false
	}
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		s = s[1:]
		neg = true
	}
	// TZif v3 permits transition times up to +/-167 hours (168h covers full week).
	hours, s, ok := parsePOSIXInt(s, 0, 168)
	if !ok {
		return 0, "", false
	}
	off := hours * secondsPerHour
	if len(s) > 0 && s[0] == ':' {
		mins, next, ok := parsePOSIXInt(s[1:], 0, 59)
		if !ok {
			return 0, "", false
		}
		off += mins * secondsPerMinute
		s = next
		if len(s) > 0 && s[0] == ':' {
			secs, next, ok := parsePOSIXInt(s[1:], 0, 59)
			if !ok {
				return 0, "", false
			}
			off += secs
			s = next
		}
	}
	if neg {
		off = -off
	}
	return off, s, true
}

func parsePOSIXRuleDate(s string) (ruleDate, string, bool) {
	if s == "" {
		return ruleDate{}, "", false
	}
	var r ruleDate
	switch s[0] {
	case 'J':
		d, next, ok := parsePOSIXInt(s[1:], 1, 365)
		if !ok {
			return ruleDate{}, "", false
		}
		r.kind = ruleJulianNoLeap
		r.day = d
		s = next
	case 'M':
		mon, next, ok := parsePOSIXInt(s[1:], 1, 12)
		if !ok || next == "" || next[0] != '.' {
			return ruleDate{}, "", false
		}
		week, next, ok := parsePOSIXInt(next[1:], 1, 5)
		if !ok || next == "" || next[0] != '.' {
			return ruleDate{}, "", false
		}
		wday, next, ok := parsePOSIXInt(next[1:], 0, 6)
		if !ok {
			return ruleDate{}, "", false
		}
		r.kind = ruleMonthWeekDay
		r.mon = mon
		r.week = week
		r.wday = wday
		s = next
	default:
		d, next, ok := parsePOSIXInt(s, 0, 365)
		if !ok {
			return ruleDate{}, "", false
		}
		r.kind = ruleJulianZero
		r.day = d
		s = next
	}

	if len(s) > 0 && s[0] == '/' {
		sec, next, ok := parsePOSIXOffset(s[1:])
		if !ok {
			return ruleDate{}, "", false
		}
		r.sec = sec
		s = next
	} else {
		r.sec = 2 * secondsPerHour
	}
	return r, s, true
}

func parsePOSIXInt(s string, minVal, maxVal int) (val int, rest string, ok bool) {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, "", false
	}
	n := 0
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		n = n*10 + int(s[i]-'0')
		if n > maxVal {
			return 0, "", false
		}
		i++
	}
	if n < minVal {
		return 0, "", false
	}
	return n, s[i:], true
}

type zoneInterval struct {
	start, end int64 // [start, end) in Unix seconds
	offset     int32
	name       string
	isDST      bool
}

// lookup returns the constant-offset interval containing Unix timestamp sec.
func (z *Zone) lookup(sec int64) zoneInterval {
	if len(z.trans) == 0 {
		if z.posix != nil {
			return z.posix.lookup(sec, math.MinInt64)
		}
		t := z.types[z.firstZone]
		return zoneInterval{
			start: math.MinInt64, end: math.MaxInt64,
			offset: t.offset, name: t.name, isDST: t.isDST,
		}
	}

	if sec < z.trans[0].when {
		t := z.types[z.firstZone]
		return zoneInterval{
			start: math.MinInt64, end: z.trans[0].when,
			offset: t.offset, name: t.name, isDST: t.isDST,
		}
	}

	// Binary search for the largest i with trans[i].when <= sec.
	lo, hi := 0, len(z.trans)
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if z.trans[mid].when <= sec {
			lo = mid
		} else {
			hi = mid
		}
	}

	if lo == len(z.trans)-1 {
		if z.posix != nil {
			return z.posix.lookup(sec, z.trans[lo].when)
		}
		t := z.types[z.trans[lo].index]
		return zoneInterval{
			start: z.trans[lo].when, end: math.MaxInt64,
			offset: t.offset, name: t.name, isDST: t.isDST,
		}
	}

	t := z.types[z.trans[lo].index]
	return zoneInterval{
		start: z.trans[lo].when, end: z.trans[lo+1].when,
		offset: t.offset, name: t.name, isDST: t.isDST,
	}
}

func (p *posixRule) lookup(sec, minStart int64) zoneInterval {
	if !p.hasDST {
		return zoneInterval{
			start: minStart, end: math.MaxInt64,
			offset: p.stdOffset, name: p.stdName, isDST: false,
		}
	}

	// A local transition rule can land in the adjacent UTC year (for example,
	// J1/0 in UTC+2 occurs on Dec 31 22:00 UTC of the previous year). Compute
	// transitions across [year-2, year+2] so we always bracket sec with true
	// transition instants rather than synthetic Jan 1 UTC boundaries.
	type posixEvent struct {
		when   int64
		offset int32
		name   string
		isDST  bool
	}
	year := time.Unix(sec, 0).UTC().Year()
	var events [10]posixEvent
	n := 0
	for y := year - 2; y <= year+2; y++ {
		events[n] = posixEvent{
			when:   ruleUTC(y, p.start, p.stdOffset),
			offset: p.dstOffset,
			name:   p.dstName,
			isDST:  true,
		}
		n++
		events[n] = posixEvent{
			when:   ruleUTC(y, p.end, p.dstOffset),
			offset: p.stdOffset,
			name:   p.stdName,
			isDST:  false,
		}
		n++
	}

	// Insertion-sort chronologically; on an exact tie (e.g. permanent DST where
	// end(y) == start(y+1)), place end before start so start wins when collapsed.
	for i := 1; i < n; i++ {
		cur := events[i]
		j := i - 1
		for j >= 0 && (events[j].when > cur.when || (events[j].when == cur.when && events[j].isDST && !cur.isDST)) {
			events[j+1] = events[j]
			j--
		}
		events[j+1] = cur
	}

	// Collapse coincident transitions (keeping the last, which is DST on ties).
	m := 0
	for i := 0; i < n; i++ {
		if m > 0 && events[m-1].when == events[i].when {
			events[m-1] = events[i]
		} else {
			events[m] = events[i]
			m++
		}
	}

	// Find the largest index i with events[i].when <= sec.
	idx := -1
	for i := 0; i < m; i++ {
		if events[i].when <= sec {
			idx = i
		} else {
			break
		}
	}

	var iv zoneInterval
	switch {
	case idx < 0:
		// Defensive fallback if sec preceded every generated event.
		first := events[0]
		if first.isDST {
			iv = zoneInterval{start: math.MinInt64, end: first.when, offset: p.stdOffset, name: p.stdName, isDST: false}
		} else {
			iv = zoneInterval{start: math.MinInt64, end: first.when, offset: p.dstOffset, name: p.dstName, isDST: true}
		}
	case idx == m-1:
		ev := events[idx]
		iv = zoneInterval{start: ev.when, end: math.MaxInt64, offset: ev.offset, name: ev.name, isDST: ev.isDST}
	default:
		ev := events[idx]
		iv = zoneInterval{start: ev.when, end: events[idx+1].when, offset: ev.offset, name: ev.name, isDST: ev.isDST}
	}
	if iv.start < minStart {
		iv.start = minStart
	}
	return iv
}

// ruleUTC computes the exact UTC Unix timestamp of rule r in year, assuming
// prevOffset is the active UTC offset immediately before the transition.
func ruleUTC(year int, r ruleDate, prevOffset int32) int64 {
	var dayUTC int64
	switch r.kind {
	case ruleJulianNoLeap:
		// Jn: 1..365, never counting Feb 29.
		yStart := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
		day := r.day - 1
		if isLeap(year) && r.day >= 60 {
			day++
		}
		dayUTC = yStart + int64(day)*secondsPerDay
	case ruleJulianZero:
		// n: 0..365, counting Feb 29 in leap years.
		yStart := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
		dayUTC = yStart + int64(r.day)*secondsPerDay
	case ruleMonthWeekDay:
		first := time.Date(year, time.Month(r.mon), 1, 0, 0, 0, 0, time.UTC)
		delta := (r.wday - int(first.Weekday()) + 7) % 7
		dom := 1 + delta + (r.week-1)*7
		if r.week == 5 {
			if maxDay := daysInMonth(year, r.mon); dom > maxDay {
				dom -= 7
			}
		}
		dayUTC = first.Unix() + int64(dom-1)*secondsPerDay
	}
	return dayUTC + int64(r.sec) - int64(prevOffset)
}

func isLeap(year int) bool {
	return year%4 == 0 && (year%100 != 0 || year%400 == 0)
}

func daysInMonth(year, mon int) int {
	switch mon {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if isLeap(year) {
			return 29
		}
		return 28
	default:
		return 31
	}
}
