package index

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/blevesearch/vellum"

	"github.com/jasiek/typetown/internal/geonames"
)

// Index is an open, queryable index.
type Index struct {
	m        *Manifest
	fst      *vellum.FST
	hotFST   *vellum.FST
	ccHotFST *vellum.FST
	mapped   []*mapping // everything to release on Close
	records  []byte
	offsets  []byte // little-endian uint32 per record, plus a trailing sentinel

	postings []byte
	hotList  []byte
	ccHot    []byte
	tz       *tzStore // optional auxiliary timezones.bin; nil when absent
}

// OpenOptions tunes how an index is brought into memory.
type OpenOptions struct {
	// NoMmap reads the index files onto the heap instead of mapping them. The
	// default (mapping) is what lets replicas share one copy of the index; this
	// exists for callers that would rather have a snapshot immune to the files
	// being replaced underneath them.
	NoMmap bool
}

// LatLon is a point on the earth, in decimal degrees.
type LatLon struct{ Lat, Lon float64 }

// SearchOptions tunes a single query.
type SearchOptions struct {
	Limit int     // results to return; defaults to 10
	Home  string  // ISO-3166 alpha-2 of the caller's country; "" disables the bias
	Near  *LatLon // where the caller is; supersedes Home when set
	// Pool caps how many candidates a scan may gather. It only applies to
	// prefixes that were not hot enough to earn a precomputed list, which by
	// construction have few keys beneath them, and never to a search restricted
	// to Countries, which considers every match.
	Pool int
	// Countries restricts results to these ISO-3166 alpha-2 codes; empty means
	// everywhere. Codes the index has no places for match nothing. A restricted
	// search ranks every match in those countries, not a sample: its results are
	// exactly the best Limit of them.
	Countries []string
}

// Open loads an index directory, mapping its files read-only.
func Open(dir string) (*Index, error) { return OpenWith(dir, OpenOptions{}) }

// OpenWith loads an index directory with explicit options.
func OpenWith(dir string, opts OpenOptions) (ix *Index, err error) {
	mf, err := os.ReadFile(filepath.Join(dir, manifestFile))
	if err != nil {
		return nil, fmt.Errorf("open index: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(mf, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if m.Version != FormatVersion {
		return nil, fmt.Errorf("index format v%d, this build reads v%d; rebuild the index", m.Version, FormatVersion)
	}

	idx := &Index{m: &m}
	// Anything already acquired must be released if a later step fails, or the
	// caller is left holding mappings it has no handle to.
	defer func() {
		if err != nil {
			idx.Close()
		}
	}()

	load := func(name string) ([]byte, error) {
		mp, err := openMapping(filepath.Join(dir, name), !opts.NoMmap)
		if err != nil {
			return nil, err
		}
		idx.mapped = append(idx.mapped, mp)
		return mp.data, nil
	}

	if idx.records, err = load(recordsFile); err != nil {
		return nil, err
	}
	if idx.offsets, err = load(recordsIdx); err != nil {
		return nil, err
	}
	if idx.postings, err = load(postingsFile); err != nil {
		return nil, err
	}
	if idx.hotList, err = load(hotFile); err != nil {
		return nil, err
	}
	if idx.ccHot, err = load(countryHotFile); err != nil {
		return nil, err
	}
	if want := (m.Records + 1) * 4; len(idx.offsets) != want {
		return nil, fmt.Errorf("%s is %d bytes, want %d for %d records", recordsIdx, len(idx.offsets), want, m.Records)
	}

	if idx.fst, err = vellum.Open(filepath.Join(dir, fstFile)); err != nil {
		return nil, fmt.Errorf("open fst: %w", err)
	}
	if idx.hotFST, err = vellum.Open(filepath.Join(dir, hotFSTFile)); err != nil {
		return nil, fmt.Errorf("open hot fst: %w", err)
	}
	if idx.ccHotFST, err = vellum.Open(filepath.Join(dir, countryHotFSTFile)); err != nil {
		return nil, fmt.Errorf("open country hot fst: %w", err)
	}

	// Speculatively load the auxiliary timezone dataset when present; its
	// absence is not an error and simply leaves timezone lookups unavailable.
	if mp, terr := openMapping(filepath.Join(dir, timezonesFile), !opts.NoMmap); terr == nil {
		idx.mapped = append(idx.mapped, mp)
		store, serr := openTZStore(mp.data, m.Records)
		if serr != nil {
			return nil, fmt.Errorf("open %s: %w", timezonesFile, serr)
		}
		idx.tz = store
	} else if !errors.Is(terr, os.ErrNotExist) {
		return nil, terr
	}

	return idx, nil
}

// recordAt returns the encoded bytes of one record. Offsets are read straight
// out of the mapped index, so opening never touches records.bin.
func (ix *Index) recordAt(ord uint32) ([]byte, error) {
	if int(ord)+1 >= len(ix.offsets)/4 {
		return nil, fmt.Errorf("record ordinal %d out of range", ord)
	}
	start := binary.LittleEndian.Uint32(ix.offsets[ord*4:])
	end := binary.LittleEndian.Uint32(ix.offsets[(ord+1)*4:])
	if start > end || int(end) > len(ix.records) {
		return nil, fmt.Errorf("record %d spans [%d,%d) of %d bytes", ord, start, end, len(ix.records))
	}
	return ix.records[start:end], nil
}

func (ix *Index) Manifest() *Manifest { return ix.m }

// Close releases the FSTs and unmaps every mapped file.
func (ix *Index) Close() error {
	var err error
	if ix.fst != nil {
		err = ix.fst.Close()
		ix.fst = nil
	}
	if ix.hotFST != nil {
		if herr := ix.hotFST.Close(); err == nil {
			err = herr
		}
		ix.hotFST = nil
	}
	if ix.ccHotFST != nil {
		if herr := ix.ccHotFST.Close(); err == nil {
			err = herr
		}
		ix.ccHotFST = nil
	}
	for _, mp := range ix.mapped {
		if merr := mp.Close(); err == nil {
			err = merr
		}
	}
	ix.mapped = nil
	ix.records, ix.offsets, ix.postings, ix.hotList, ix.ccHot = nil, nil, nil, nil, nil
	ix.tz = nil
	return err
}

type candidate struct {
	ord   uint32
	score float64
}

// Search returns the best matches for a query, ranked.
//
// The query is folded the same way keys were at build time, then used as a
// prefix over the FST. Each matching key yields a posting list already in
// descending score order, so ranking is a merge rather than a scan.
func (ix *Index) Search(query string, opts SearchOptions) ([]Result, error) {
	if opts.Limit <= 0 {
		opts.Limit = 10
	}
	if opts.Pool <= 0 {
		opts.Pool = 20000
	}
	q := geonames.Fold(query)
	if q == "" {
		return nil, nil
	}

	best := make(map[uint32]float64, 1024)
	keep := func(ord uint32, score float64) {
		if cur, ok := best[ord]; !ok || score > cur {
			best[ord] = score
		}
	}

	var cands []candidate
	if len(opts.Countries) > 0 {
		var err error
		if cands, err = ix.searchCountries(q, opts, best, keep); err != nil {
			return nil, err
		}
	} else {
		hot, err := ix.gatherHot(q, keep)
		if err != nil {
			return nil, err
		}
		if !hot {
			if err := ix.gatherScan(q, opts.Pool, keep); err != nil {
				return nil, err
			}
		}
		cands = ix.rank(best, opts)
	}

	if len(cands) > opts.Limit {
		cands = cands[:opts.Limit]
	}
	out := make([]Result, 0, len(cands))
	for _, c := range cands {
		r, err := ix.decode(c.ord)
		if err != nil {
			return nil, err
		}
		r.Score = c.score
		out = append(out, r)
	}
	return out, nil
}

// rank applies the caller-dependent bonuses to the gathered candidates and
// sorts them best first.
//
// Where the caller is depends on the caller, so it cannot be baked into the
// stored scores; it is applied here, over the pool, before trimming.
//
// The country and the position add rather than replace one another. They are
// not the same statement: the country says "somewhere you might mean", the
// position says "how far away". Letting the position replace the country made
// results worse, because at a typical distance proximity is worth less than
// the flat country bonus; taking the larger of the two was no better, because
// the flat bonus then swamps proximity entirely and two towns in the caller's
// own country stop being distinguishable — which is most of what a position
// is for.
func (ix *Index) rank(best map[uint32]float64, opts SearchOptions) []candidate {
	cands := make([]candidate, 0, len(best))
	for ord, s := range best {
		cands = append(cands, candidate{ord, s})
	}
	if opts.Home != "" || opts.Near != nil {
		home := -1
		if opts.Home != "" {
			home = ix.countryIndex(opts.Home)
		}
		for i := range cands {
			bonus := 0.0
			if home >= 0 && ix.countryOf(cands[i].ord) == home {
				bonus += HomeBonus
			}
			if opts.Near != nil {
				if lat, lon, ok := ix.coordsOf(cands[i].ord); ok {
					bonus += nearness(distanceKm(opts.Near.Lat, opts.Near.Lon, lat, lon))
				}
			}
			cands[i].score += bonus
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].ord < cands[j].ord
	})
	return cands
}

// searchCountries answers a query restricted to some countries, considering
// every match in them.
//
// Each country's own range is walked, unless the prefix is hot within that
// country, in which case its shortlist is read instead. A shortlist is only a
// sample, so it is trusted only when it provably holds everything that could
// rank: whatever it left out scored no higher than its last entry, and the
// caller's bonuses can lift that by at most HomeBonus plus NearBonus. If that
// ceiling still reaches the cut-off for the requested Limit, something left out
// could have made the results, and the country is walked after all.
func (ix *Index) searchCountries(q string, opts SearchOptions, best map[uint32]float64, keep func(uint32, float64)) ([]candidate, error) {
	type shortlist struct {
		country int
		floor   float64 // the lowest stored score on the list
	}
	var (
		it    vellum.FSTIterator
		short []shortlist
	)
	for _, c := range ix.countryIndexes(opts.Countries) {
		floor, n, err := ix.gatherCountryHot(c, q, keep)
		if err != nil {
			return nil, err
		}
		switch {
		case n >= hotK:
			short = append(short, shortlist{c, floor})
		case n > 0:
			// A shortlist with room to spare holds every record beneath it.
		default:
			if _, err := ix.scanCountry(&it, c, q, math.MaxInt, keep); err != nil {
				return nil, err
			}
		}
	}
	cands := ix.rank(best, opts)
	if len(short) == 0 {
		return cands, nil
	}

	cutoff := math.Inf(-1)
	if len(cands) >= opts.Limit {
		cutoff = cands[opts.Limit-1].score
	}
	home := -1
	if opts.Home != "" {
		home = ix.countryIndex(opts.Home)
	}
	walked := false
	for _, s := range short {
		ceiling := s.floor
		if s.country == home {
			ceiling += HomeBonus
		}
		if opts.Near != nil {
			ceiling += NearBonus
		}
		// A tie can still win on ordinal, so only a strictly lower ceiling is safe.
		if ceiling < cutoff {
			continue
		}
		if _, err := ix.scanCountry(&it, s.country, q, math.MaxInt, keep); err != nil {
			return nil, err
		}
		walked = true
	}
	if walked {
		cands = ix.rank(best, opts)
	}
	return cands, nil
}

// gatherCountryHot reads a country's shortlist for a prefix, plus the exact
// match on the query itself, which the shortlist cannot carry the bonus for. It
// reports how many entries the shortlist had, zero meaning the prefix is not hot
// in that country, and the score of the last.
func (ix *Index) gatherCountryHot(c int, q string, keep func(uint32, float64)) (floor float64, n int, err error) {
	key := appendCountryKey(nil, c, q)
	off, ok, err := ix.ccHotFST.Get(key)
	if err != nil {
		return 0, 0, fmt.Errorf("country hot lookup %q: %w", q, err)
	}
	if !ok {
		return 0, 0, nil
	}
	if err := ix.eachEntry(ix.ccHot, off, func(ord uint32, score float64) bool {
		keep(ord, score)
		floor = score
		n++
		return true
	}); err != nil {
		return 0, 0, err
	}
	poff, exact, err := ix.fst.Get(key)
	if err != nil {
		return 0, 0, fmt.Errorf("exact lookup %q: %w", q, err)
	}
	if exact {
		if err := ix.eachEntry(ix.postings, poff, func(ord uint32, score float64) bool {
			keep(ord, score+ExactBonus)
			return true
		}); err != nil {
			return 0, 0, err
		}
	}
	return floor, n, nil
}

// gatherHot serves a prefix that has a precomputed shortlist, and reports
// whether it did. The shortlist is a ranked sample rather than the whole range,
// so an exact hit on the query itself is added separately: it carries a bonus
// the build-time score could not know about. Names are keyed by country, so
// that takes one lookup per country.
func (ix *Index) gatherHot(q string, keep func(uint32, float64)) (bool, error) {
	off, ok, err := ix.hotFST.Get([]byte(q))
	if err != nil {
		return false, fmt.Errorf("hot lookup %q: %w", q, err)
	}
	if !ok {
		return false, nil
	}
	if err := ix.eachEntry(ix.hotList, off, func(ord uint32, score float64) bool {
		keep(ord, score)
		return true
	}); err != nil {
		return false, err
	}
	r, err := ix.fst.Reader()
	if err != nil {
		return false, fmt.Errorf("exact lookup %q: %w", q, err)
	}
	key := make([]byte, 0, countryKeyLen+len(q))
	for c := range ix.m.Countries {
		key = appendCountryKey(key[:0], c, q)
		poff, exact, err := r.Get(key)
		if err != nil {
			return false, fmt.Errorf("exact lookup %q: %w", q, err)
		}
		if !exact {
			continue
		}
		if err := ix.eachEntry(ix.postings, poff, func(ord uint32, score float64) bool {
			keep(ord, score+ExactBonus)
			return true
		}); err != nil {
			return false, err
		}
	}
	return true, nil
}

// gatherScan walks every key under a prefix, country by country. It is only
// reached for prefixes that were not hot, which by construction have few keys
// beneath them, so the pool ceiling is a safety net rather than a sampling
// policy.
func (ix *Index) gatherScan(q string, pool int, keep func(uint32, float64)) error {
	var it vellum.FSTIterator // reused across countries: building one allocates
	n := 0
	for c := range ix.m.Countries {
		used, err := ix.scanCountry(&it, c, q, pool-n, keep)
		if err != nil {
			return err
		}
		if n += used; n >= pool {
			break
		}
	}
	return nil
}

// scanCountry walks every key under a prefix within one country, keeping at
// most budget postings, and reports how many it kept.
func (ix *Index) scanCountry(it *vellum.FSTIterator, c int, q string, budget int, keep func(uint32, float64)) (int, error) {
	lo := appendCountryKey(nil, c, q)
	n := 0
	err := it.Reset(ix.fst, lo, prefixSuccessor(string(lo)), nil)
	for err == nil {
		key, off := it.Current()
		bonus := 0.0
		if len(key) == len(lo) {
			bonus = ExactBonus
		}
		if perr := ix.eachEntry(ix.postings, off, func(ord uint32, score float64) bool {
			keep(ord, score+bonus)
			n++
			return n < budget
		}); perr != nil {
			return n, perr
		}
		if n >= budget {
			break
		}
		err = it.Next()
	}
	if err != nil && err != vellum.ErrIteratorDone {
		return n, fmt.Errorf("search %q: %w", q, err)
	}
	return n, nil
}

// countryIndexes resolves country codes to manifest indexes, ignoring case,
// duplicates and codes the index has no places for.
func (ix *Index) countryIndexes(codes []string) []int {
	out := make([]int, 0, len(codes))
	for _, cc := range codes {
		c := ix.countryIndex(strings.ToUpper(strings.TrimSpace(cc)))
		if c >= 0 && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func (ix *Index) countryIndex(cc string) int {
	for i, c := range ix.m.Countries {
		if c == cc {
			return i
		}
	}
	return -1
}

// eachEntry decodes a (count, then count x (ordinal, score)) list. Both
// postings.bin and hot.bin use this encoding.
func (ix *Index) eachEntry(src []byte, off uint64, fn func(ord uint32, score float64) bool) error {
	if off >= uint64(len(src)) {
		return fmt.Errorf("list offset %d out of range", off)
	}
	buf := src[off:]
	n, w := binary.Uvarint(buf)
	if w <= 0 {
		return fmt.Errorf("list offset %d: bad count", off)
	}
	buf = buf[w:]
	for i := uint64(0); i < n; i++ {
		ord, w1 := binary.Uvarint(buf)
		if w1 <= 0 {
			return fmt.Errorf("list offset %d: bad ordinal", off)
		}
		buf = buf[w1:]
		sc, w2 := binary.Varint(buf)
		if w2 <= 0 {
			return fmt.Errorf("list offset %d: bad score", off)
		}
		buf = buf[w2:]
		if !fn(uint32(ord), float64(sc)/scoreScale) {
			return nil
		}
	}
	return nil
}

// coordsOf decodes just far enough into a record to read its position.
func (ix *Index) coordsOf(ord uint32) (lat, lon float64, ok bool) {
	b, err := ix.recordAt(ord)
	if err != nil {
		return 0, 0, false
	}
	if _, w := binary.Uvarint(b); w > 0 { // id
		b = b[w:]
	} else {
		return 0, 0, false
	}
	la, w1 := binary.Varint(b)
	if w1 <= 0 {
		return 0, 0, false
	}
	lo, w2 := binary.Varint(b[w1:])
	if w2 <= 0 {
		return 0, 0, false
	}
	return float64(la) / coordScale, float64(lo) / coordScale, true
}

// countryOf decodes just far enough into a record to read its country index.
func (ix *Index) countryOf(ord uint32) int {
	b, err := ix.recordAt(ord)
	if err != nil {
		return -1
	}
	for i := 0; i < 5; i++ { // id, lat, lon, population, feature
		_, w := binary.Uvarint(b)
		if w <= 0 {
			return -1
		}
		b = b[w:]
	}
	cc, w := binary.Uvarint(b)
	if w <= 0 {
		return -1
	}
	return int(cc)
}

func (ix *Index) decode(ord uint32) (Result, error) {
	b, err := ix.recordAt(ord)
	if err != nil {
		return Result{}, err
	}
	read := func() (uint64, error) {
		v, w := binary.Uvarint(b)
		if w <= 0 {
			return 0, fmt.Errorf("record %d: truncated", ord)
		}
		b = b[w:]
		return v, nil
	}
	readSigned := func() (int64, error) {
		v, w := binary.Varint(b)
		if w <= 0 {
			return 0, fmt.Errorf("record %d: truncated", ord)
		}
		b = b[w:]
		return v, nil
	}
	id, err := read()
	if err != nil {
		return Result{}, err
	}
	lat, err := readSigned()
	if err != nil {
		return Result{}, err
	}
	lon, err := readSigned()
	if err != nil {
		return Result{}, err
	}
	pop, err := read()
	if err != nil {
		return Result{}, err
	}
	fc, err := read()
	if err != nil {
		return Result{}, err
	}
	cc, err := read()
	if err != nil {
		return Result{}, err
	}
	reg, err := read()
	if err != nil {
		return Result{}, err
	}
	nlen, err := read()
	if err != nil {
		return Result{}, err
	}
	if uint64(len(b)) < nlen {
		return Result{}, fmt.Errorf("record %d: name truncated", ord)
	}
	res := Result{
		ID: int32(id), Name: string(b[:nlen]),
		Lat: float64(lat) / coordScale, Lon: float64(lon) / coordScale,
		Population: int64(pop),
	}
	if int(fc) < len(ix.m.FeatureCodes) {
		res.Kind = ix.m.FeatureCodes[fc]
	}
	if int(cc) < len(ix.m.Countries) {
		res.CC = ix.m.Countries[cc]
		res.Country = ix.m.CountryNames[cc]
	}
	if reg > 0 && int(reg) < len(ix.m.Regions) {
		res.Region = ix.m.Regions[reg]
	}
	if ix.tz != nil {
		res.Timezone = ix.tz.timezoneOf(ord)
	}
	return res, nil
}

// prefixSuccessor returns the exclusive upper bound of a prefix range: the
// smallest byte string greater than every string starting with p.
func prefixSuccessor(p string) []byte {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			out := make([]byte, i+1)
			copy(out, b[:i+1])
			out[i]++
			return out
		}
	}
	return nil // p is all 0xff: no upper bound
}
