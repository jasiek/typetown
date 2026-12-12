package tz

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// DSTPolicy controls how ToUTC resolves wall-clock times that fall in a DST
// spring-forward gap (non-existent) or a fall-back fold (ambiguous).
type DSTPolicy int

const (
	// DSTStrict rejects ambiguous and non-existent local times with
	// *AmbiguousTimeError (wrapping ErrAmbiguousTime) or *NonExistentTimeError
	// (wrapping ErrNonExistentTime).
	DSTStrict DSTPolicy = iota
	// DSTEarlier picks the earlier UTC instant for an ambiguous local time
	// (typically summer time before clocks fall back) and advances a
	// non-existent gap time forward by the skipped duration.
	DSTEarlier
	// DSTLater picks the later UTC instant for an ambiguous local time
	// (typically standard time after clocks fall back) and advances a
	// non-existent gap time forward by the skipped duration.
	DSTLater
)

// Sentinel errors returned by timezone lookup and conversion helpers.
var (
	ErrNoTimezones     = errors.New("typetown: index has no timezone data")
	ErrUnknownTimezone = errors.New("typetown: unknown timezone")
	ErrAmbiguousTime   = errors.New("typetown: local time is ambiguous")
	ErrNonExistentTime = errors.New("typetown: local time does not exist")
)

// AmbiguousTimeError is returned by ToUTC under DSTStrict when a wall-clock
// time occurs twice (for example during an autumn DST fall-back). Callers can
// match it with errors.Is(err, ErrAmbiguousTime) or inspect Earlier and Later
// with errors.As.
type AmbiguousTimeError struct {
	Zone    string
	Local   time.Time // wall-clock time as supplied (in UTC location for formatting)
	Earlier time.Time // earlier UTC instant (before the transition)
	Later   time.Time // later UTC instant (after the transition)
}

func (e *AmbiguousTimeError) Error() string {
	return fmt.Sprintf("typetown: local time %s in %s is ambiguous (occurs at %s and %s)",
		e.Local.Format("2006-01-02 15:04:05"), e.Zone,
		e.Earlier.Format(time.RFC3339), e.Later.Format(time.RFC3339))
}

func (e *AmbiguousTimeError) Unwrap() error { return ErrAmbiguousTime }

// NonExistentTimeError is returned by ToUTC under DSTStrict when a wall-clock
// time falls in a spring-forward gap and never occurred in the zone. Callers
// can match it with errors.Is(err, ErrNonExistentTime) or inspect Gap,
// Transition, and Adjusted with errors.As.
type NonExistentTimeError struct {
	Zone       string
	Local      time.Time     // wall-clock time as supplied (in UTC location for formatting)
	Gap        time.Duration // duration skipped at the transition
	Transition time.Time     // UTC instant when the offset jumped forward
	Adjusted   time.Time     // UTC instant obtained by shifting forward by Gap
}

func (e *NonExistentTimeError) Error() string {
	return fmt.Sprintf("typetown: local time %s in %s does not exist (skipped by %s transition at %s)",
		e.Local.Format("2006-01-02 15:04:05"), e.Zone, e.Gap, e.Transition.Format(time.RFC3339))
}

func (e *NonExistentTimeError) Unwrap() error { return ErrNonExistentTime }

// OffsetAt returns the zone abbreviation, UTC offset in seconds east of UTC,
// and DST flag active at the given instant.
func (z *Zone) OffsetAt(utc time.Time) (name string, offset int, isDST bool) {
	iv := z.lookup(utc.Unix())
	return iv.name, int(iv.offset), iv.isDST
}

// ToLocal converts an instant to local time in z.
func (z *Zone) ToLocal(utc time.Time) time.Time {
	return utc.In(z.loc)
}

// ToUTC interprets local's wall-clock components (year, month, day, hour,
// minute, second, nanosecond) in z and converts them to a UTC time.Time.
// Any Location attached to local is ignored.
func (z *Zone) ToUTC(local time.Time, policy DSTPolicy) (time.Time, error) {
	y, mo, d := local.Date()
	h, mi, s := local.Clock()
	ns := local.Nanosecond()

	// Express the requested wall-clock time as a UTC timestamp so arithmetic
	// against integer offsets is exact.
	wall := time.Date(y, mo, d, h, mi, s, 0, time.UTC)
	wallSec := wall.Unix()

	// Earth timezone offsets stay well within +/-24h; scanning +/-48h around
	// wallSec is guaranteed to cover every interval that could map to wallSec.
	const window = 48 * secondsPerHour
	lo := wallSec - window
	hi := wallSec + window

	// Walk all constant-offset intervals intersecting [lo, hi), merging
	// adjacent intervals with identical offsets so synthetic year boundaries
	// from POSIX rule evaluation never look like transitions.
	var intervals []zoneInterval
	cursor := lo
	for cursor < hi {
		iv := z.lookup(cursor)
		if n := len(intervals); n > 0 && intervals[n-1].offset == iv.offset && intervals[n-1].end == iv.start {
			intervals[n-1].end = iv.end
		} else {
			intervals = append(intervals, iv)
		}
		if iv.end == math.MaxInt64 || iv.end <= cursor {
			break
		}
		cursor = iv.end
	}

	// On each interval [start, end) with offset off, u + off == wallSec has a
	// solution iff start <= wallSec - off < end.
	var matches []int64
	for _, iv := range intervals {
		u := wallSec - int64(iv.offset)
		if u >= iv.start && u < iv.end {
			matches = append(matches, u)
		}
	}

	switch len(matches) {
	case 1:
		return time.Unix(matches[0], int64(ns)).UTC(), nil

	case 0:
		// Spring-forward gap: find the transition whose skipped wall-clock
		// range [T + offPrev, T + offNext) contains wallSec.
		for i := 1; i < len(intervals); i++ {
			prev, next := intervals[i-1], intervals[i]
			if next.offset <= prev.offset {
				continue
			}
			T := next.start
			gapStart := T + int64(prev.offset)
			gapEnd := T + int64(next.offset)
			if wallSec >= gapStart && wallSec < gapEnd {
				delta := wallSec - gapStart
				adjusted := time.Unix(T+delta, int64(ns)).UTC()
				if policy == DSTStrict {
					return time.Time{}, &NonExistentTimeError{
						Zone:       z.name,
						Local:      time.Unix(wallSec, int64(ns)).UTC(),
						Gap:        time.Duration(next.offset-prev.offset) * time.Second,
						Transition: time.Unix(T, 0).UTC(),
						Adjusted:   adjusted,
					}
				}
				return adjusted, nil
			}
		}
		return time.Time{}, fmt.Errorf("typetown: cannot resolve local time %s in %s", wall.Format("2006-01-02 15:04:05"), z.name)

	default:
		// Fall-back fold: matches are already in ascending chronological order.
		earlier := time.Unix(matches[0], int64(ns)).UTC()
		later := time.Unix(matches[len(matches)-1], int64(ns)).UTC()
		switch policy {
		case DSTEarlier:
			return earlier, nil
		case DSTLater:
			return later, nil
		default:
			return time.Time{}, &AmbiguousTimeError{
				Zone:    z.name,
				Local:   time.Unix(wallSec, int64(ns)).UTC(),
				Earlier: earlier,
				Later:   later,
			}
		}
	}
}
