package index

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/jasiek/typetown/internal/tz"
)

const (
	tzMagic         = "TTTZ"
	tzFormatVersion = 1
	tzHeaderSize    = 28
	tzZoneEntrySize = 16
	maxTimezones    = 0xFFFE // 0 is reserved for "unassigned"
)

// tzStore is the read-only view of the optional auxiliary timezones.bin file.
//
// Binary layout (all integers little-endian):
//
//	Header (28 bytes):
//	  [0..4)   magic        "TTTZ"
//	  [4..6)   version      uint16 (1)
//	  [6..8)   flags        uint16 (0)
//	  [8..12)  recordCount  uint32 (must match Manifest.Records)
//	  [12..16) zoneCount    uint32 (number of unique IANA timezones)
//	  [16..20) recArrayOff  uint32 (byte offset to per-record uint16 table)
//	  [20..24) zoneTableOff uint32 (byte offset to zone directory table)
//	  [24..28) blobOff      uint32 (byte offset to names and TZif payloads)
//
//	Record table at recArrayOff:
//	  recordCount * uint16  (0 = no timezone; 1..zoneCount = 1-based zone index)
//
//	Zone directory at zoneTableOff (sorted by name):
//	  zoneCount * 16 bytes: (nameOff, nameLen, tzifOff, tzifLen uint32)
//
//	Blob section at blobOff:
//	  UTF-8 zone names and deduplicated raw RFC 8536 TZif (v1–v3) files.
type tzStore struct {
	data        []byte
	recArray    []byte
	recordCount int
	zones       []tzEntry
	byName      map[string]int
}

type tzEntry struct {
	name    string
	tzifOff uint32
	tzifLen uint32

	once sync.Once
	zone *tz.Zone
	err  error
}

func openTZStore(data []byte, wantRecords int) (*tzStore, error) {
	if len(data) < tzHeaderSize {
		return nil, fmt.Errorf("truncated header (%d bytes)", len(data))
	}
	if uint64(len(data)) > math.MaxUint32 {
		return nil, fmt.Errorf("exceeds maximum size (%d bytes)", len(data))
	}
	if string(data[:4]) != tzMagic {
		return nil, fmt.Errorf("bad magic %q", data[:4])
	}
	ver := binary.LittleEndian.Uint16(data[4:6])
	if ver != tzFormatVersion {
		return nil, fmt.Errorf("timezone format v%d, this build reads v%d", ver, tzFormatVersion)
	}
	recCount := binary.LittleEndian.Uint32(data[8:12])
	if int(recCount) != wantRecords {
		return nil, fmt.Errorf("record count %d does not match index (%d)", recCount, wantRecords)
	}
	zoneCount := binary.LittleEndian.Uint32(data[12:16])
	if zoneCount > maxTimezones {
		return nil, fmt.Errorf("zone count %d exceeds maximum %d", zoneCount, maxTimezones)
	}
	recArrayOff := uint64(binary.LittleEndian.Uint32(data[16:20]))
	zoneTableOff := uint64(binary.LittleEndian.Uint32(data[20:24]))
	blobOff := uint64(binary.LittleEndian.Uint32(data[24:28]))
	fileLen := uint64(len(data))

	recArrayEnd := recArrayOff + uint64(recCount)*2
	if recArrayOff < tzHeaderSize || recArrayEnd > fileLen {
		return nil, fmt.Errorf("record table [%d,%d) out of bounds (%d bytes)", recArrayOff, recArrayEnd, fileLen)
	}
	zoneTableEnd := zoneTableOff + uint64(zoneCount)*tzZoneEntrySize
	if zoneTableOff < recArrayEnd || zoneTableEnd > fileLen {
		return nil, fmt.Errorf("zone directory [%d,%d) out of bounds (%d bytes)", zoneTableOff, zoneTableEnd, fileLen)
	}
	if blobOff < zoneTableEnd || blobOff > fileLen {
		return nil, fmt.Errorf("blob offset %d out of bounds (%d bytes)", blobOff, fileLen)
	}

	zones := make([]tzEntry, zoneCount)
	byName := make(map[string]int, zoneCount)
	for i := range zones {
		off := int(zoneTableOff) + i*tzZoneEntrySize
		nameOff := binary.LittleEndian.Uint32(data[off : off+4])
		nameLen := binary.LittleEndian.Uint32(data[off+4 : off+8])
		tzifOff := binary.LittleEndian.Uint32(data[off+8 : off+12])
		tzifLen := binary.LittleEndian.Uint32(data[off+12 : off+16])

		nameEnd := uint64(nameOff) + uint64(nameLen)
		if uint64(nameOff) < blobOff || nameEnd > fileLen || nameLen == 0 {
			return nil, fmt.Errorf("zone %d name [%d,+%d) out of bounds", i, nameOff, nameLen)
		}
		tzifEnd := uint64(tzifOff) + uint64(tzifLen)
		if uint64(tzifOff) < blobOff || tzifEnd > fileLen || tzifLen == 0 {
			return nil, fmt.Errorf("zone %d TZif [%d,+%d) out of bounds", i, tzifOff, tzifLen)
		}
		name := string(data[uint64(nameOff):nameEnd]) // copies out of mapped slice
		zones[i] = tzEntry{name: name, tzifOff: tzifOff, tzifLen: tzifLen}
		byName[name] = i
	}

	return &tzStore{
		data:        data,
		recArray:    data[recArrayOff:recArrayEnd],
		recordCount: int(recCount),
		zones:       zones,
		byName:      byName,
	}, nil
}

// timezoneOf returns the IANA timezone name for record ord, or "" if none.
func (s *tzStore) timezoneOf(ord uint32) string {
	if s == nil || int(ord) >= s.recordCount {
		return ""
	}
	idx := binary.LittleEndian.Uint16(s.recArray[int(ord)*2:])
	if idx == 0 || int(idx) > len(s.zones) {
		return ""
	}
	return s.zones[idx-1].name
}

// names returns all IANA timezone names present in the auxiliary dataset.
func (s *tzStore) names() []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s.zones))
	for i := range s.zones {
		out[i] = s.zones[i].name
	}
	return out
}

// zone lazily parses and caches the TZif rules for name.
func (s *tzStore) zone(name string) (*tz.Zone, error) {
	if s == nil {
		return nil, tz.ErrNoTimezones
	}
	i, ok := s.byName[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", tz.ErrUnknownTimezone, name)
	}
	e := &s.zones[i]
	e.once.Do(func() {
		start := uint64(e.tzifOff)
		raw := s.data[start : start+uint64(e.tzifLen)]
		e.zone, e.err = tz.Parse(e.name, raw)
	})
	if e.err != nil {
		return nil, e.err
	}
	return e.zone, nil
}

// HasTimezones reports whether the auxiliary timezones.bin dataset was loaded.
func (ix *Index) HasTimezones() bool {
	return ix != nil && ix.tz != nil
}

// Timezones returns the sorted list of IANA timezone names in the auxiliary
// dataset, or nil when no timezone dataset is loaded.
func (ix *Index) Timezones() []string {
	if ix == nil || ix.tz == nil {
		return nil
	}
	return ix.tz.names()
}

// Location returns a *time.Location backed by the auxiliary dataset's TZif data.
func (ix *Index) Location(name string) (*time.Location, error) {
	if ix == nil || ix.tz == nil {
		return nil, tz.ErrNoTimezones
	}
	z, err := ix.tz.zone(name)
	if err != nil {
		return nil, err
	}
	return z.Location(), nil
}

// ToLocal converts utc to local time in the named timezone using the auxiliary
// dataset's TZif rules.
func (ix *Index) ToLocal(name string, utc time.Time) (time.Time, error) {
	if ix == nil || ix.tz == nil {
		return time.Time{}, tz.ErrNoTimezones
	}
	z, err := ix.tz.zone(name)
	if err != nil {
		return time.Time{}, err
	}
	return z.ToLocal(utc), nil
}

// ToUTC interprets local's wall-clock components in the named timezone and
// converts them to UTC according to policy.
func (ix *Index) ToUTC(name string, local time.Time, policy tz.DSTPolicy) (time.Time, error) {
	if ix == nil || ix.tz == nil {
		return time.Time{}, tz.ErrNoTimezones
	}
	z, err := ix.tz.zone(name)
	if err != nil {
		return time.Time{}, err
	}
	return z.ToUTC(local, policy)
}

func (b *builder) internTimezone(name string) (uint16, error) {
	if name == "" {
		return 0, nil
	}
	if idx, ok := b.tzIdx[name]; ok {
		return idx, nil
	}
	if len(b.tzs) >= maxTimezones {
		return 0, fmt.Errorf("more than %d distinct timezones", maxTimezones)
	}
	b.tzs = append(b.tzs, name)
	idx := uint16(len(b.tzs)) // 1-based; 0 means unassigned
	b.tzIdx[name] = idx
	return idx, nil
}

// writeTimezones writes the auxiliary timezones.bin file holding the per-record
// timezone assignments and full IANA TZif rules for every referenced zone.
func (b *builder) writeTimezones() error {
	recCount := len(b.recTZ)
	zoneCount := len(b.tzs)

	// Sort zones by name so the on-disk file is deterministic, and build a
	// mapping from build-time 1-based index to sorted 1-based index.
	sortedNames := make([]string, zoneCount)
	copy(sortedNames, b.tzs)
	sort.Strings(sortedNames)

	remap := make([]uint16, zoneCount+1)
	for newIdx, name := range sortedNames {
		oldIdx := b.tzIdx[name]
		remap[oldIdx] = uint16(newIdx + 1)
	}

	// Load and validate TZif bytes for each referenced zone, deduplicating
	// identical payloads (such as IANA links/aliases).
	type blobSpan struct {
		off uint32
		ln  uint32
	}
	type zoneRecord struct {
		name    string
		namePos blobSpan
		tzifPos blobSpan
	}

	recArrayOff := uint64(tzHeaderSize)
	recArraySize := uint64(recCount) * 2
	// Pad zoneTableOff to 4-byte alignment.
	zoneTableOff := (recArrayOff + recArraySize + 3) &^ 3
	zoneTableSize := uint64(zoneCount) * tzZoneEntrySize
	blobOff := zoneTableOff + zoneTableSize

	var blob []byte
	var dirEntries []zoneRecord
	if zoneCount > 0 {
		src, err := tz.OpenSource(b.opts.TZDataPath)
		if err != nil {
			return fmt.Errorf("open tzdata for %s: %w", timezonesFile, err)
		}
		defer src.Close()

		dirEntries = make([]zoneRecord, zoneCount)
		dedup := make(map[[32]byte]blobSpan, zoneCount)

		for i, name := range sortedNames {
			raw, err := src.Load(name)
			if err != nil {
				return fmt.Errorf("load timezone %q: %w", name, err)
			}
			// Validate at build time so readers never encounter corrupt TZif.
			if _, err := tz.Parse(name, raw); err != nil {
				return fmt.Errorf("validate timezone %q: %w", name, err)
			}

			nameOff := blobOff + uint64(len(blob))
			blob = append(blob, name...)
			nameSpan := blobSpan{off: uint32(nameOff), ln: uint32(len(name))}

			sum := sha256.Sum256(raw)
			tzSpan, ok := dedup[sum]
			if !ok {
				tOff := blobOff + uint64(len(blob))
				blob = append(blob, raw...)
				tzSpan = blobSpan{off: uint32(tOff), ln: uint32(len(raw))}
				dedup[sum] = tzSpan
			}
			dirEntries[i] = zoneRecord{name: name, namePos: nameSpan, tzifPos: tzSpan}
		}
	}

	totalSize := blobOff + uint64(len(blob))
	if totalSize > math.MaxUint32 {
		return fmt.Errorf("%s exceeds 4 GiB (%d bytes)", timezonesFile, totalSize)
	}

	f, err := os.Create(filepath.Join(b.opts.OutDir, timezonesFile))
	if err != nil {
		return fmt.Errorf("create %s: %w", timezonesFile, err)
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 1<<20)

	var hdr [tzHeaderSize]byte
	copy(hdr[0:4], tzMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], tzFormatVersion)
	binary.LittleEndian.PutUint16(hdr[6:8], 0)
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(recCount))
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(zoneCount))
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(recArrayOff))
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(zoneTableOff))
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(blobOff))
	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("write %s header: %w", timezonesFile, err)
	}

	var u16 [2]byte
	for _, oldIdx := range b.recTZ {
		binary.LittleEndian.PutUint16(u16[:], remap[oldIdx])
		if _, err := w.Write(u16[:]); err != nil {
			return fmt.Errorf("write %s record table: %w", timezonesFile, err)
		}
	}
	if pad := zoneTableOff - (recArrayOff + recArraySize); pad > 0 {
		var zeros [4]byte
		if _, err := w.Write(zeros[:pad]); err != nil {
			return fmt.Errorf("write %s padding: %w", timezonesFile, err)
		}
	}

	var ent [tzZoneEntrySize]byte
	for _, e := range dirEntries {
		binary.LittleEndian.PutUint32(ent[0:4], e.namePos.off)
		binary.LittleEndian.PutUint32(ent[4:8], e.namePos.ln)
		binary.LittleEndian.PutUint32(ent[8:12], e.tzifPos.off)
		binary.LittleEndian.PutUint32(ent[12:16], e.tzifPos.ln)
		if _, err := w.Write(ent[:]); err != nil {
			return fmt.Errorf("write %s zone table: %w", timezonesFile, err)
		}
	}
	if len(blob) > 0 {
		if _, err := w.Write(blob); err != nil {
			return fmt.Errorf("write %s blobs: %w", timezonesFile, err)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush %s: %w", timezonesFile, err)
	}
	return nil
}
