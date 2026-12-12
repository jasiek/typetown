package index

import (
	"bufio"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/blevesearch/vellum"

	"github.com/jasiek/typetown/internal/geonames"
)

// BuildOptions configures a build.
type BuildOptions struct {
	DumpPath     string // allCountries.zip
	AltNamesPath string // alternateNamesV2.zip; optional but strongly recommended
	Admin1Path   string
	CountryPath  string
	OutDir       string
	Filter       geonames.Filter
	// HotThreshold overrides how many keys a prefix needs before it earns a
	// precomputed shortlist. Zero selects the default.
	HotThreshold int
	// NoTimezones skips writing the auxiliary timezones.bin dataset.
	NoTimezones bool
	// TZDataPath overrides where IANA TZif files are read from (a zoneinfo
	// directory or zip archive). Empty auto-discovers system or Go tzdata.
	TZDataPath string
	Progress   func(stage string, n int)
}

// keyRef is one edge from a name to a record, held in a flat slice with the key
// bytes in a shared arena. 16.6M of these are live at once during a full build,
// so the struct is kept to 12 bytes and the strings are not.
type keyRef struct {
	off   uint32 // into arena
	ln    uint16
	class uint8
	ord   uint32 // record ordinal
}

type builder struct {
	opts   BuildOptions
	tables geonames.Tables

	arena []byte
	keys  []keyRef

	recOffsets []uint32  // ordinal -> offset into records.bin
	prominence []float32 // ordinal -> prominence
	recCountry []uint16  // ordinal -> country index, which leads its names.fst keys
	recTZ      []uint16  // ordinal -> 1-based timezone index (0 = unassigned)
	idToOrd    map[int32]uint32

	countries    []string
	countryNames []string
	countryIdx   map[string]int
	regions      []string
	regionIdx    map[string]int
	features     []string
	featureIdx   map[string]int
	tzs          []string
	tzIdx        map[string]uint16
}

// Build reads the GeoNames inputs and writes a queryable index into OutDir.
func Build(opts BuildOptions) (*Manifest, error) {
	if opts.Progress == nil {
		opts.Progress = func(string, int) {}
	}
	if opts.HotThreshold <= 0 {
		opts.HotThreshold = defaultHotThreshold
	}
	tables, err := geonames.LoadTables(opts.Admin1Path, opts.CountryPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return nil, fmt.Errorf("create index dir: %w", err)
	}

	b := &builder{
		opts: opts, tables: tables,
		idToOrd:    make(map[int32]uint32, 1<<20),
		countryIdx: map[string]int{}, regionIdx: map[string]int{}, featureIdx: map[string]int{},
		tzIdx: map[string]uint16{},
	}
	if err := b.writeRecords(); err != nil {
		return nil, err
	}
	if err := b.addAltNames(); err != nil {
		return nil, err
	}
	return b.writeIndex()
}

// writeRecords streams the dump straight to records.bin, emitting the primary
// and ascii keys as it goes. Nothing is held in memory except the offsets, the
// prominence scores and the key arena.
func (b *builder) writeRecords() error {
	f, err := os.Create(filepath.Join(b.opts.OutDir, recordsFile))
	if err != nil {
		return fmt.Errorf("create records: %w", err)
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 1<<20)

	var off uint32
	var buf []byte
	err = geonames.ReadDump(b.opts.DumpPath, b.opts.Filter, func(r *geonames.Record) error {
		ord := uint32(len(b.recOffsets))
		b.recOffsets = append(b.recOffsets, off)
		b.idToOrd[r.ID] = ord

		p := Prominence(r)
		b.prominence = append(b.prominence, float32(p))

		buf = b.encodeRecord(buf[:0], r)
		cc := b.countryIdx[r.CountryCode]
		if cc >= maxCountries {
			return fmt.Errorf("more than %d countries: a names.fst key cannot tell them apart", maxCountries)
		}
		b.recCountry = append(b.recCountry, uint16(cc))
		if !b.opts.NoTimezones {
			tzID, err := b.internTimezone(r.Timezone)
			if err != nil {
				return err
			}
			b.recTZ = append(b.recTZ, tzID)
		}
		n, err := w.Write(buf)
		if err != nil {
			return fmt.Errorf("write record: %w", err)
		}
		off += uint32(n)

		b.addKey(r.Name, ord, geonames.ClassPrimary)
		if r.ASCIIName != "" && r.ASCIIName != r.Name {
			b.addKey(r.ASCIIName, ord, geonames.ClassPrimary)
		}
		if len(b.recOffsets)%500_000 == 0 {
			b.opts.Progress("records", len(b.recOffsets))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush records: %w", err)
	}
	b.recOffsets = append(b.recOffsets, off) // sentinel: end of the last record
	b.opts.Progress("records", len(b.recOffsets)-1)
	return b.writeRecordIndex()
}

// writeRecordIndex stores where each record starts.
//
// The offsets could be recovered at open time by walking records.bin, and once
// were. That is fine when the file is read onto the heap anyway, but it defeats
// a memory map: the walk would fault in all 146 MB at startup, which is exactly
// the cost mapping exists to avoid. 20 MB of file buys back a lazy open.
func (b *builder) writeRecordIndex() error {
	f, err := os.Create(filepath.Join(b.opts.OutDir, recordsIdx))
	if err != nil {
		return fmt.Errorf("create record index: %w", err)
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 1<<20)
	var buf [4]byte
	for _, off := range b.recOffsets {
		binary.LittleEndian.PutUint32(buf[:], off)
		if _, err := w.Write(buf[:]); err != nil {
			return fmt.Errorf("write record index: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush record index: %w", err)
	}
	return nil
}

func (b *builder) addAltNames() error {
	if b.opts.AltNamesPath == "" {
		return nil
	}
	// A name in one of the country's own languages counts as official.
	official := func(gid int32, lang string) bool {
		return lang == "en"
	}
	n := 0
	err := geonames.ReadAltNames(b.opts.AltNamesPath,
		func(gid int32) bool { _, ok := b.idToOrd[gid]; return ok },
		official,
		func(a geonames.AltName) error {
			ord, ok := b.idToOrd[a.GeonameID]
			if !ok {
				return nil
			}
			b.addKey(a.Name, ord, a.Class)
			n++
			if n%2_000_000 == 0 {
				b.opts.Progress("alt names", n)
			}
			return nil
		})
	if err != nil {
		return err
	}
	b.opts.Progress("alt names", n)
	return nil
}

func (b *builder) addKey(name string, ord uint32, class geonames.Class) {
	k := geonames.Fold(name)
	if k == "" || len(k) > 255 {
		return // empty, or long enough to be data error rather than a place name
	}
	b.keys = append(b.keys, keyRef{
		off: uint32(len(b.arena)), ln: uint16(len(k)), class: uint8(class), ord: ord,
	})
	b.arena = append(b.arena, k...)
}

func (b *builder) key(r keyRef) []byte { return b.arena[r.off : r.off+uint32(r.ln)] }

// sameKey reports whether two edges share a names.fst key: the same name in the
// same country.
func (b *builder) sameKey(x, y keyRef) bool {
	return b.recCountry[x.ord] == b.recCountry[y.ord] && slices.Equal(b.key(x), b.key(y))
}

// writeIndex sorts the keys, writes each key's posting list in descending score
// order, and builds the FST over the keys pointing at those lists.
func (b *builder) writeIndex() (*Manifest, error) {
	// Hot prefixes are found across every country at once, so they need the keys
	// in name order. names.fst wants them grouped by country instead, so they are
	// sorted once for each.
	b.opts.Progress("sorting keys", len(b.keys))
	b.sortKeys(false)
	hots := b.collectHot(false)
	if err := b.writeHot(hotFSTFile, hotFile, hots); err != nil {
		return nil, err
	}
	b.opts.Progress("hot prefixes", len(hots))

	b.sortKeys(true)
	ccHots := b.collectHot(true)
	if err := b.writeHot(countryHotFSTFile, countryHotFile, ccHots); err != nil {
		return nil, err
	}
	b.opts.Progress("country hot prefixes", len(ccHots))

	pf, err := os.Create(filepath.Join(b.opts.OutDir, postingsFile))
	if err != nil {
		return nil, fmt.Errorf("create postings: %w", err)
	}
	defer pf.Close()
	pw := bufio.NewWriterSize(pf, 1<<20)

	ff, err := os.Create(filepath.Join(b.opts.OutDir, fstFile))
	if err != nil {
		return nil, fmt.Errorf("create fst: %w", err)
	}
	defer ff.Close()
	fw := bufio.NewWriterSize(ff, 1<<20)
	fst, err := vellum.New(fw, nil)
	if err != nil {
		return nil, fmt.Errorf("new fst: %w", err)
	}

	var (
		poff     uint64
		nkeys    int
		npost    int
		scratch  []byte
		kbuf     []byte
		postings []keyRef
	)
	flush := func() error {
		if len(postings) == 0 {
			return nil
		}
		scratch = scratch[:0]
		scratch = binary.AppendUvarint(scratch, uint64(len(postings)))
		// Ordinals are stored plainly rather than delta-coded: a list is sorted
		// by score, not by ordinal, so the deltas would not be monotonic.
		for _, p := range postings {
			scratch = binary.AppendUvarint(scratch, uint64(p.ord))
			s := EdgeScore(float64(b.prominence[p.ord]), geonames.Class(p.class))
			scratch = binary.AppendVarint(scratch, int64(s*scoreScale))
		}
		kbuf = appendCountryKey(kbuf[:0], int(b.recCountry[postings[0].ord]), b.key(postings[0]))
		if err := fst.Insert(kbuf, poff); err != nil {
			return fmt.Errorf("fst insert: %w", err)
		}
		n, err := pw.Write(scratch)
		if err != nil {
			return fmt.Errorf("write postings: %w", err)
		}
		poff += uint64(n)
		nkeys++
		npost += len(postings)
		postings = postings[:0]
		return nil
	}

	for i, k := range b.keys {
		if i > 0 && !b.sameKey(k, b.keys[i-1]) {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		// One record can reach the same key by several names; keep its best.
		dup := false
		for _, p := range postings {
			if p.ord == k.ord {
				dup = true
				break
			}
		}
		if !dup {
			postings = append(postings, k)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := fst.Close(); err != nil {
		return nil, fmt.Errorf("close fst: %w", err)
	}
	if err := fw.Flush(); err != nil {
		return nil, fmt.Errorf("flush fst: %w", err)
	}
	if err := pw.Flush(); err != nil {
		return nil, fmt.Errorf("flush postings: %w", err)
	}
	b.opts.Progress("keys", nkeys)

	if !b.opts.NoTimezones {
		if err := b.writeTimezones(); err != nil {
			return nil, err
		}
		b.opts.Progress("timezones", len(b.tzs))
	} else if err := os.Remove(filepath.Join(b.opts.OutDir, timezonesFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale %s: %w", timezonesFile, err)
	}

	m := &Manifest{
		Version: FormatVersion, Built: time.Now().UTC().Format(time.RFC3339),
		Source: "geonames", Records: len(b.recOffsets) - 1, Keys: nkeys, Postings: npost,
		HotPrefixes: len(hots), CountryHotPrefixes: len(ccHots),
		HotThreshold: b.opts.HotThreshold, HotK: hotK,
		Countries: b.countries, CountryNames: b.countryNames,
		Regions: b.regions, FeatureCodes: b.features,
		Filter: describeFilter(b.opts.Filter),
	}
	return m, b.writeManifest(m)
}

// sortKeys orders the keys by name, or by country and then name, and within one
// key highest score first, so a posting list is written already sorted.
func (b *builder) sortKeys(byCountry bool) {
	slices.SortFunc(b.keys, func(x, y keyRef) int {
		if byCountry {
			if c := cmp.Compare(b.recCountry[x.ord], b.recCountry[y.ord]); c != 0 {
				return c
			}
		}
		if c := strings.Compare(string(b.key(x)), string(b.key(y))); c != 0 {
			return c
		}
		sx := EdgeScore(float64(b.prominence[x.ord]), geonames.Class(x.class))
		sy := EdgeScore(float64(b.prominence[y.ord]), geonames.Class(y.class))
		switch {
		case sx > sy:
			return -1
		case sx < sy:
			return 1
		}
		return int(x.ord) - int(y.ord)
	})
}

func (b *builder) writeManifest(m *Manifest) error {
	f, err := os.Create(filepath.Join(b.opts.OutDir, manifestFile))
	if err != nil {
		return fmt.Errorf("create manifest: %w", err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

// encodeRecord packs one place. Strings that repeat across millions of records
// (country, region, feature code) are stored as indexes into manifest tables.
func (b *builder) encodeRecord(dst []byte, r *geonames.Record) []byte {
	dst = binary.AppendUvarint(dst, uint64(r.ID))
	dst = binary.AppendVarint(dst, int64(r.Lat*coordScale))
	dst = binary.AppendVarint(dst, int64(r.Lon*coordScale))
	dst = binary.AppendUvarint(dst, uint64(r.Population))
	dst = binary.AppendUvarint(dst, uint64(b.internFeature(r.FeatureCode)))
	dst = binary.AppendUvarint(dst, uint64(b.internCountry(r.CountryCode)))
	dst = binary.AppendUvarint(dst, uint64(b.internRegion(b.tables.Region(r.CountryCode, r.Admin1Code))))
	dst = binary.AppendUvarint(dst, uint64(len(r.Name)))
	return append(dst, r.Name...)
}

func (b *builder) internFeature(code string) int {
	if i, ok := b.featureIdx[code]; ok {
		return i
	}
	b.featureIdx[code] = len(b.features)
	b.features = append(b.features, code)
	return len(b.features) - 1
}

func (b *builder) internCountry(cc string) int {
	if i, ok := b.countryIdx[cc]; ok {
		return i
	}
	b.countryIdx[cc] = len(b.countries)
	b.countries = append(b.countries, cc)
	b.countryNames = append(b.countryNames, b.tables.Country(cc))
	return len(b.countries) - 1
}

// internRegion reserves index 0 for "no region", which is a real answer for
// city-states rather than a missing value.
func (b *builder) internRegion(name string) int {
	if name == "" {
		return 0
	}
	if i, ok := b.regionIdx[name]; ok {
		return i
	}
	if len(b.regions) == 0 {
		b.regions = append(b.regions, "")
	}
	b.regionIdx[name] = len(b.regions)
	b.regions = append(b.regions, name)
	return len(b.regions) - 1
}

func describeFilter(f geonames.Filter) string {
	var parts []string
	if f.Countries != nil {
		cc := make([]string, 0, len(f.Countries))
		for c := range f.Countries {
			cc = append(cc, c)
		}
		sort.Strings(cc)
		parts = append(parts, "countries="+strings.Join(cc, ","))
	}
	if f.MinPopulation > 0 {
		parts = append(parts, fmt.Sprintf("min-population=%d", f.MinPopulation))
	}
	if f.IncludeParts {
		parts = append(parts, "include-parts")
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " ")
}

type hotEntry struct {
	prefix string
	list   []candidate
}

// collectHot precomputes a ranked shortlist for every prefix with enough keys
// beneath it that scanning them on each keystroke would be too slow.
//
// With byCountry unset, prefixes span every country and b.keys must be sorted
// by name. With it set, each country's prefixes are counted on their own,
// b.keys must be sorted by country and then name, and each prefix is emitted
// as a country key.
//
// Either way every prefix's keys are contiguous, so one pass suffices: a prefix
// ends exactly where the current key stops sharing it with the previous one, or
// where the country changes.
func (b *builder) collectHot(byCountry bool) []hotEntry {
	var hots []hotEntry
	levels := make([]*topK, maxPrefixLen+1)
	counts := make([]int, maxPrefixLen+1)
	for i := 1; i <= maxPrefixLen; i++ {
		levels[i] = newTopK()
	}

	var prev []byte
	prevCC := -1
	// flush closes out every prefix level at or below `from`, emitting the ones
	// that turned out to be hot.
	flush := func(from int) {
		for L := maxPrefixLen; L >= from; L-- {
			if counts[L] >= b.opts.HotThreshold && L <= len(prev) {
				prefix := string(prev[:L])
				if byCountry {
					prefix = string(appendCountryKey(nil, prevCC, prefix))
				}
				hots = append(hots, hotEntry{prefix, levels[L].drain()})
			}
			levels[L].reset()
			counts[L] = 0
		}
	}

	for i, k := range b.keys {
		key := b.key(k)
		cc := -1
		if byCountry {
			cc = int(b.recCountry[k.ord])
		}
		newKey := i == 0 || cc != prevCC || !slices.Equal(key, prev)
		if i > 0 && newKey {
			if cc != prevCC {
				flush(1) // a new country closes every prefix of the last one
			} else {
				flush(commonPrefixLen(key, prev) + 1)
			}
		}
		score := EdgeScore(float64(b.prominence[k.ord]), geonames.Class(k.class))
		for L := 1; L <= min(len(key), maxPrefixLen); L++ {
			if newKey {
				counts[L]++
			}
			// Postings arrive in descending score order, so once a key can no
			// longer beat the retained minimum, neither can the rest of it.
			if score > levels[L].min() {
				levels[L].add(k.ord, score)
			}
		}
		prev, prevCC = key, cc
	}
	flush(1)
	return hots
}

// writeHot writes shortlists to an FST from prefix to list offset, and the
// lists themselves in the posting-list encoding.
func (b *builder) writeHot(fstName, listName string, hots []hotEntry) error {
	slices.SortFunc(hots, func(x, y hotEntry) int { return strings.Compare(x.prefix, y.prefix) })

	hf, err := os.Create(filepath.Join(b.opts.OutDir, listName))
	if err != nil {
		return fmt.Errorf("create hot lists: %w", err)
	}
	defer hf.Close()
	hw := bufio.NewWriterSize(hf, 1<<20)

	ff, err := os.Create(filepath.Join(b.opts.OutDir, fstName))
	if err != nil {
		return fmt.Errorf("create hot fst: %w", err)
	}
	defer ff.Close()
	fw := bufio.NewWriterSize(ff, 1<<20)
	fst, err := vellum.New(fw, nil)
	if err != nil {
		return fmt.Errorf("new hot fst: %w", err)
	}

	var off uint64
	var scratch []byte
	for _, h := range hots {
		scratch = scratch[:0]
		scratch = binary.AppendUvarint(scratch, uint64(len(h.list)))
		for _, c := range h.list {
			scratch = binary.AppendUvarint(scratch, uint64(c.ord))
			scratch = binary.AppendVarint(scratch, int64(c.score*scoreScale))
		}
		if err := fst.Insert([]byte(h.prefix), off); err != nil {
			return fmt.Errorf("hot fst insert %q: %w", h.prefix, err)
		}
		n, err := hw.Write(scratch)
		if err != nil {
			return fmt.Errorf("write hot list: %w", err)
		}
		off += uint64(n)
	}
	if err := fst.Close(); err != nil {
		return fmt.Errorf("close hot fst: %w", err)
	}
	if err := fw.Flush(); err != nil {
		return fmt.Errorf("flush hot fst: %w", err)
	}
	if err := hw.Flush(); err != nil {
		return fmt.Errorf("flush hot lists: %w", err)
	}
	return nil
}
