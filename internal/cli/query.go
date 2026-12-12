package cli

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/jasiek/typetown/internal/index"
)

func runQuery(env Env, args []string) error {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	var (
		dir      = fs.String("index", "index", "index directory")
		limit    = fs.Int("limit", 10, "results to return")
		home     = fs.String("home", "", "ISO country code to bias results toward, e.g. US")
		only     = fs.String("countries", "", "comma-separated ISO country codes to restrict results to, e.g. US,CA")
		asJSON   = fs.Bool("json", false, "emit results as JSON")
		pool     = fs.Int("pool", 2000, "candidates to consider before ranking")
		lat      = fs.Float64("lat", 0, "latitude of the user, to rank nearby places higher")
		lon      = fs.Float64("lon", 0, "longitude of the user; must accompany -lat")
		interact = fs.Bool("i", false, "interactive mode: read queries from stdin")
	)
	fs.Usage = func() {
		fmt.Fprintf(env.Stderr, "usage: typetown query [flags] <query>\n       typetown query -i [flags]\n\nlook up places by name prefix\n\nflags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return errParsed
	}

	ix, err := index.Open(*dir)
	if err != nil {
		return err
	}
	defer ix.Close()

	opts := index.SearchOptions{
		Limit: *limit, Home: strings.ToUpper(*home), Pool: *pool, Countries: splitList(*only),
	}
	// Coordinates supersede the country hint, so only take them when given.
	latSet, lonSet := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "lat":
			latSet = true
		case "lon":
			lonSet = true
		}
	})
	if latSet != lonSet {
		return fmt.Errorf("query: -lat and -lon must be given together")
	}
	if latSet {
		opts.Near = &index.LatLon{Lat: *lat, Lon: *lon}
	}

	if *interact {
		if fs.NArg() > 0 {
			return fmt.Errorf("query: -i takes no query argument")
		}
		// On a real terminal, search incrementally as the user types. When stdin
		// is a pipe or a file there are no keystrokes to react to, so fall back
		// to reading whole lines.
		if fd, ok := terminalFd(env.Stdin); ok {
			return liveSearch(env, ix, opts, *asJSON, fd)
		}
		return interactive(env, ix, opts, *asJSON)
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errParsed
	}
	return one(env, ix, strings.Join(fs.Args(), " "), opts, *asJSON, false)
}

type queryResult struct {
	index.Result
	LocalTime string `json:"localTime,omitempty"`
}

func toQueryResult(ix *index.Index, r index.Result, now time.Time) queryResult {
	qr := queryResult{Result: r}
	if r.Timezone != "" {
		if lt, err := ix.ToLocal(r.Timezone, now); err == nil {
			qr.LocalTime = lt.Format(time.RFC3339)
		}
	}
	return qr
}

func one(env Env, ix *index.Index, q string, opts index.SearchOptions, asJSON, timed bool) error {
	start := time.Now()
	res, err := ix.Search(q, opts)
	if err != nil {
		return err
	}
	took := time.Since(start)
	now := env.now()

	if asJSON {
		out := make([]queryResult, len(res))
		for i, r := range res {
			out[i] = toQueryResult(ix, r, now)
		}
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if len(res) == 0 {
		fmt.Fprintf(env.Stdout, "no matches for %q\n", q)
		return nil
	}
	for _, r := range res {
		fmt.Fprintf(env.Stdout, "  %-46s  %9.4f, %9.4f  %s\n", place(r), r.Lat, r.Lon, detail(ix, r, now))
	}
	if timed {
		fmt.Fprintf(env.Stdout, "  (%d results in %s)\n", len(res), took.Round(time.Microsecond))
	}
	return nil
}

// place renders the locality the way a user reads it: town, region, country.
func place(r index.Result) string {
	parts := make([]string, 0, 3)
	for _, s := range []string{r.Name, r.Region, r.Country} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

func detail(ix *index.Index, r index.Result, now time.Time) string {
	var parts []string
	if r.Population > 0 {
		parts = append(parts, fmt.Sprintf("pop %d", r.Population))
	}
	parts = append(parts, r.Kind)
	if r.Timezone != "" {
		if lt, err := ix.ToLocal(r.Timezone, now); err == nil {
			parts = append(parts, fmt.Sprintf("%s (%s)", r.Timezone, lt.Format("2006-01-02 15:04 MST")))
		} else {
			parts = append(parts, r.Timezone)
		}
	}
	return strings.Join(parts, ", ")
}

// terminalFd reports the file descriptor behind r when it is an interactive
// terminal. Env holds an io.Reader so tests can substitute a buffer, so the
// concrete file has to be recovered here.
func terminalFd(r io.Reader) (int, bool) {
	f, ok := r.(interface{ Fd() uintptr })
	if !ok {
		return 0, false
	}
	fd := int(f.Fd())
	return fd, term.IsTerminal(fd)
}

// interactive is the line-based fallback for non-terminal input.
func interactive(env Env, ix *index.Index, opts index.SearchOptions, asJSON bool) error {
	m := ix.Manifest()
	fmt.Fprintf(env.Stdout, "typetown %s — %d places, %d keys. Type a place name; blank line or ctrl-d to quit.\n",
		Version(), m.Records, m.Keys)
	if opts.Home != "" {
		fmt.Fprintf(env.Stdout, "biasing results toward %s\n", opts.Home)
	}
	if len(opts.Countries) > 0 {
		fmt.Fprintf(env.Stdout, "only places in %s\n", strings.Join(opts.Countries, ", "))
	}
	sc := bufio.NewScanner(env.Stdin)
	for {
		fmt.Fprint(env.Stdout, "> ")
		if !sc.Scan() {
			fmt.Fprintln(env.Stdout)
			return sc.Err()
		}
		q := strings.TrimSpace(sc.Text())
		if q == "" {
			return nil
		}
		if err := one(env, ix, q, opts, asJSON, true); err != nil {
			fmt.Fprintf(env.Stderr, "typetown: %v\n", err)
		}
	}
}
