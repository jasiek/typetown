package typetown

import (
	"errors"
	"fmt"
	"time"

	"github.com/jasiek/typetown/internal/tz"
)

// DSTPolicy controls how ToUTC resolves local wall-clock times that fall in a
// summer-time spring-forward gap (non-existent) or an autumn fall-back fold
// (ambiguous).
type DSTPolicy int

const (
	// DSTStrict rejects ambiguous and non-existent local times with
	// *AmbiguousTimeError (wrapping ErrAmbiguousTime) or *NonExistentTimeError
	// (wrapping ErrNonExistentTime).
	DSTStrict DSTPolicy = iota
	// DSTEarlier picks the earlier UTC instant for an ambiguous local time
	// (typically summer time before clocks fall back) and shifts a
	// non-existent gap time forward by the skipped duration.
	DSTEarlier
	// DSTLater picks the later UTC instant for an ambiguous local time
	// (typically standard time after clocks fall back) and shifts a
	// non-existent gap time forward by the skipped duration.
	DSTLater
)

// Sentinel errors returned by timezone lookup and conversion methods.
var (
	// ErrNoTimezones is returned when the open index has no auxiliary
	// timezones.bin dataset.
	ErrNoTimezones = errors.New("typetown: index has no timezone data")
	// ErrUnknownTimezone is returned when a timezone name is not present in
	// the auxiliary dataset.
	ErrUnknownTimezone = errors.New("typetown: unknown timezone")
	// ErrAmbiguousTime is returned by ToUTC under DSTStrict when a local
	// wall-clock time occurs twice during a DST fall-back transition.
	ErrAmbiguousTime = errors.New("typetown: local time is ambiguous")
	// ErrNonExistentTime is returned by ToUTC under DSTStrict when a local
	// wall-clock time is skipped during a DST spring-forward transition.
	ErrNonExistentTime = errors.New("typetown: local time does not exist")
)

// AmbiguousTimeError is returned by ToUTC under DSTStrict when a wall-clock
// time occurs twice (for example during an autumn fall-back transition).
// Callers may match it with errors.Is(err, ErrAmbiguousTime) or inspect
// Earlier and Later with errors.As.
type AmbiguousTimeError struct {
	Zone    string
	Local   time.Time
	Earlier time.Time
	Later   time.Time
}

func (e *AmbiguousTimeError) Error() string {
	return fmt.Sprintf("typetown: local time %s in %s is ambiguous (occurs at %s and %s)",
		e.Local.Format("2006-01-02 15:04:05"), e.Zone,
		e.Earlier.Format(time.RFC3339), e.Later.Format(time.RFC3339))
}

func (e *AmbiguousTimeError) Unwrap() error { return ErrAmbiguousTime }

// NonExistentTimeError is returned by ToUTC under DSTStrict when a wall-clock
// time falls in a spring-forward gap and never occurred in the zone. Callers
// may match it with errors.Is(err, ErrNonExistentTime) or inspect Gap,
// Transition, and Adjusted with errors.As.
type NonExistentTimeError struct {
	Zone       string
	Local      time.Time
	Gap        time.Duration
	Transition time.Time
	Adjusted   time.Time
}

func (e *NonExistentTimeError) Error() string {
	return fmt.Sprintf("typetown: local time %s in %s does not exist (skipped by %s transition at %s)",
		e.Local.Format("2006-01-02 15:04:05"), e.Zone, e.Gap, e.Transition.Format(time.RFC3339))
}

func (e *NonExistentTimeError) Unwrap() error { return ErrNonExistentTime }

// HasTimezones reports whether the auxiliary timezones.bin dataset was loaded
// when the index was opened.
func (x *Index) HasTimezones() bool {
	if x == nil || x.ix == nil {
		return false
	}
	return x.ix.HasTimezones()
}

// Timezones returns the sorted list of IANA timezone names available in the
// auxiliary dataset, or nil when no timezone dataset is loaded.
func (x *Index) Timezones() []string {
	if x == nil || x.ix == nil {
		return nil
	}
	return x.ix.Timezones()
}

// Location returns a *time.Location backed by the auxiliary dataset's embedded
// IANA TZif rules, with no dependency on the host operating system's tzdata.
//
// Location is safe for concurrent use.
func (x *Index) Location(timezone string) (*time.Location, error) {
	if x == nil || x.ix == nil {
		return nil, fmt.Errorf("typetown: index is closed")
	}
	loc, err := x.ix.Location(timezone)
	if err != nil {
		return nil, mapTZError(timezone, err)
	}
	return loc, nil
}

// ToLocal converts an instant utc to local time in timezone using the
// auxiliary dataset's IANA TZif rules.
//
// ToLocal is safe for concurrent use.
func (x *Index) ToLocal(timezone string, utc time.Time) (time.Time, error) {
	if x == nil || x.ix == nil {
		return time.Time{}, fmt.Errorf("typetown: index is closed")
	}
	t, err := x.ix.ToLocal(timezone, utc)
	if err != nil {
		return time.Time{}, mapTZError(timezone, err)
	}
	return t, nil
}

// ToUTC interprets local's wall-clock components (year, month, day, hour,
// minute, second, nanosecond) in timezone and converts them to a UTC time.Time,
// ignoring any Location attached to local.
//
// DST spring-forward gaps and fall-back ambiguities are handled according to
// policy (DSTStrict, DSTEarlier, or DSTLater).
//
// ToUTC is safe for concurrent use.
func (x *Index) ToUTC(timezone string, local time.Time, policy DSTPolicy) (time.Time, error) {
	if x == nil || x.ix == nil {
		return time.Time{}, fmt.Errorf("typetown: index is closed")
	}
	t, err := x.ix.ToUTC(timezone, local, toInternalPolicy(policy))
	if err != nil {
		return time.Time{}, mapTZError(timezone, err)
	}
	return t, nil
}

func toInternalPolicy(p DSTPolicy) tz.DSTPolicy {
	switch p {
	case DSTEarlier:
		return tz.DSTEarlier
	case DSTLater:
		return tz.DSTLater
	default:
		return tz.DSTStrict
	}
}

func mapTZError(name string, err error) error {
	if errors.Is(err, tz.ErrNoTimezones) {
		return ErrNoTimezones
	}
	if errors.Is(err, tz.ErrUnknownTimezone) {
		return fmt.Errorf("%w: %q", ErrUnknownTimezone, name)
	}
	var amb *tz.AmbiguousTimeError
	if errors.As(err, &amb) {
		return &AmbiguousTimeError{
			Zone:    amb.Zone,
			Local:   amb.Local,
			Earlier: amb.Earlier,
			Later:   amb.Later,
		}
	}
	var gap *tz.NonExistentTimeError
	if errors.As(err, &gap) {
		return &NonExistentTimeError{
			Zone:       gap.Zone,
			Local:      gap.Local,
			Gap:        gap.Gap,
			Transition: gap.Transition,
			Adjusted:   gap.Adjusted,
		}
	}
	return err
}
