package hotel

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

// Input is a route candidate, not permission to run a search. It accepts
// expressions only for fields the host can normalize deterministically.
type Input struct {
	City          string `json:"city"`
	Area          string `json:"area"`
	CheckIn       string `json:"check_in"`
	CheckOut      string `json:"check_out"`
	Guests        *int   `json:"guests"`
	NightlyBudget string `json:"nightly_budget"`
	FreeCancel    *bool  `json:"free_cancel"`
}

// InputResolution is private host state. Draft uses absolute dates and integer
// fen so an authenticated follow-up never reinterprets the previous dates.
// The caller must authorize the draft reference before passing it back.
type InputResolution struct {
	Draft   SearchQuery
	Missing []string
}

var ErrInput = errors.New("酒店条件有歧义或不合法")

var (
	budgetCNY = regexp.MustCompile(`^([0-9]{1,6})(?:\.([0-9]{1,2}))?(?:\s*元)?$`)
	weekDay   = regexp.MustCompile(`^(本周|这周|下周)([一二三四五六日天])$`)
)

// ResolveInput overlays only provided fields on an already-authorized draft.
// reference is the host clock at request admission, in the configured local
// timezone. Invalid values are rejected as a whole; callers must not retain
// or search a partially interpreted candidate.
func ResolveInput(raw string, reference time.Time, prior SearchQuery) (InputResolution, error) {
	var in Input
	if len(raw) > 2048 || reference.IsZero() || travelrun.DecodeObject(raw, &in) != nil {
		return InputResolution{}, ErrInput
	}
	q := prior
	for _, f := range []struct {
		text  string
		value *string
	}{{in.City, &q.City}, {in.Area, &q.Area}} {
		if f.text != "" {
			*f.value = strings.TrimSpace(f.text)
		}
		if s := *f.value; s != "" && (!utf8.ValidString(s) || len(s) > 120 || strings.IndexFunc(s, unicode.IsControl) >= 0) {
			return InputResolution{}, ErrInput
		}
	}
	for _, f := range []struct {
		name  string
		text  string
		value *string
	}{{"check_in", in.CheckIn, &q.CheckIn}, {"check_out", in.CheckOut, &q.CheckOut}} {
		if s := strings.TrimSpace(f.text); s != "" {
			var ok bool
			*f.value, ok = resolveDate(s, reference)
			if !ok {
				return InputResolution{}, fmt.Errorf("%w: %s", ErrInput, f.name)
			}
		}
		if *f.value != "" {
			d, err := time.Parse(time.DateOnly, *f.value)
			if err != nil || d.Format(time.DateOnly) != *f.value || *f.value < reference.Format(time.DateOnly) {
				return InputResolution{}, fmt.Errorf("%w: %s", ErrInput, f.name)
			}
		}
	}
	if in.Guests != nil {
		if *in.Guests < 1 {
			return InputResolution{}, fmt.Errorf("%w: guests", ErrInput)
		}
		q.Guests = *in.Guests
	}
	if q.Guests < 0 || q.Guests > 8 {
		return InputResolution{}, fmt.Errorf("%w: guests", ErrInput)
	}
	if in.NightlyBudget != "" {
		match := budgetCNY.FindStringSubmatch(strings.TrimSpace(in.NightlyBudget))
		if match == nil {
			return InputResolution{}, fmt.Errorf("%w: nightly_budget", ErrInput)
		}
		yuan, _ := strconv.ParseInt(match[1], 10, 64)
		fen := int64(0)
		if f := match[2]; f != "" {
			fen, _ = strconv.ParseInt(f, 10, 64)
			if len(f) == 1 {
				fen *= 10
			}
		}
		q.NightlyBudgetFen = yuan*100 + fen
		if q.NightlyBudgetFen == 0 {
			return InputResolution{}, fmt.Errorf("%w: nightly_budget", ErrInput)
		}
	}
	if q.NightlyBudgetFen < 0 || q.NightlyBudgetFen > 10_000_000 {
		return InputResolution{}, fmt.Errorf("%w: nightly_budget", ErrInput)
	}
	if in.FreeCancel != nil {
		q.FreeCancel = *in.FreeCancel
	}
	if q.CheckIn != "" && q.CheckOut != "" {
		if _, err := q.nights(); err != nil {
			return InputResolution{}, fmt.Errorf("%w: check_in/check_out", ErrInput)
		}
	}
	out := InputResolution{Draft: q}
	present := []bool{q.City != "", q.CheckIn != "", q.CheckOut != "", q.Guests != 0, q.NightlyBudgetFen != 0}
	for i, name := range missingFields {
		if !present[i] {
			out.Missing = append(out.Missing, name)
		}
	}
	if len(out.Missing) == 0 && q.validate(reference) != nil {
		return InputResolution{}, ErrInput
	}
	return out, nil
}

func resolveDate(text string, ref time.Time) (string, bool) {
	if date, err := time.Parse(time.DateOnly, text); err == nil && date.Format(time.DateOnly) == text {
		return text, true
	}
	var days int
	switch text {
	case "今天", "今晚":
	case "明天":
		days = 1
	case "后天":
		days = 2
	default:
		match := weekDay.FindStringSubmatch(text)
		if match == nil {
			return "", false
		}
		day := strings.Index("一二三四五六日天", match[2]) / len("一")
		days = min(day, 6) - (int(ref.Weekday())+6)%7 // Monday is the first day.
		if match[1] == "下周" {
			days += 7
		}
	}
	return ref.AddDate(0, 0, days).Format(time.DateOnly), true
}
