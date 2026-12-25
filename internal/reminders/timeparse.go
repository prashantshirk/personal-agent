package reminders

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const monthNames = `(jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|june?|july?|aug(?:ust)?|sep(?:t(?:ember)?)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)`

var inDuration = regexp.MustCompile(`^(?:in|after)\s+(\d{1,6})\s*(m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|week|weeks)$`)
var timeOfDay = regexp.MustCompile(`^(\d{1,2})(?:[:.](\d{2}))?\s*(am|pm)?$`)
var ampmSpace = regexp.MustCompile(`(\d{1,2}(?:[:.]\d{2})?)\s+(am|pm)\b`)
var singleUnit = regexp.MustCompile(`\b(?:an?|one)\s+(hour|minute|day|week)\b`)
var isoDate = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})\b`)
var dayMonth = regexp.MustCompile(`\b(\d{1,2})(?:st|nd|rd|th)?\s+` + monthNames + `\b(?:,?\s+(\d{4})\b)?`)
var monthDay = regexp.MustCompile(`\b` + monthNames + `\s+(\d{1,2})(?:st|nd|rd|th)?\b(?:,?\s+(\d{4})\b)?`)
var fillerPrefix = regexp.MustCompile(`^(?:every ?day|daily|every week|weekly|every month|monthly|every)\s+`)

func ParseWhen(input string, now time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		return time.Time{}, fmt.Errorf("timezone is required")
	}
	result, _, err := parseWhen(input, now, loc)
	if err != nil {
		return time.Time{}, err
	}
	if !result.After(now) {
		return time.Time{}, fmt.Errorf("%q is in the past", strings.TrimSpace(input))
	}
	return result, nil
}

func parseWhen(input string, now time.Time, loc *time.Location) (time.Time, bool, error) {
	unsupported := fmt.Errorf("unsupported time expression %q", input)
	local := now.In(loc)
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(input)); err == nil {
		return t, true, nil
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05", strings.TrimSpace(input), loc); err == nil {
		return t, true, nil
	}
	s := strings.ToLower(strings.TrimSpace(input))
	s = singleUnit.ReplaceAllString(strings.ReplaceAll(s, "half an hour", "30 minutes"), "1 $1")
	if m := inDuration.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n < 1 {
			return time.Time{}, false, fmt.Errorf("duration must be positive")
		}
		switch m[2][0] {
		case 'h':
			return now.Add(time.Duration(n) * time.Hour), true, nil
		case 'd':
			return local.AddDate(0, 0, n), true, nil
		case 'w':
			return local.AddDate(0, 0, 7*n), true, nil
		}
		return now.Add(time.Duration(n) * time.Minute), true, nil
	}
	s = normalizeWhen(s)
	base, haveDate := local, false
	setDate := func(year, month, day int) error {
		base = time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc)
		if base.Day() != day || int(base.Month()) != month {
			return fmt.Errorf("%q is not a real date", input)
		}
		haveDate = true
		return nil
	}
	var day, month, year string
	if m := isoDate.FindStringSubmatchIndex(s); m != nil {
		y, _ := strconv.Atoi(s[m[2]:m[3]])
		mo, _ := strconv.Atoi(s[m[4]:m[5]])
		d, _ := strconv.Atoi(s[m[6]:m[7]])
		if err := setDate(y, mo, d); err != nil {
			return time.Time{}, false, err
		}
		s = s[:m[0]] + " " + s[m[1]:]
	} else {
		day, month, year, s = extractDayMonth(s)
	}
	if month != "" {
		mo := strings.Index("janfebmaraprmayjunjulaugsepoctnovdec", month[:3])/3 + 1
		d, _ := strconv.Atoi(day)
		y := local.Year()
		if year != "" {
			y, _ = strconv.Atoi(year)
		} else if mo < int(local.Month()) || mo == int(local.Month()) && d < local.Day() {
			y++
		}
		if err := setDate(y, mo, d); err != nil {
			return time.Time{}, false, err
		}
	}
	clock, period := "", ""
	for _, token := range strings.Fields(strings.ReplaceAll(s, ",", " ")) {
		offset := -1
		if wd, ok := weekday(token); ok {
			if offset = (int(wd) - int(local.Weekday()) + 7) % 7; offset == 0 {
				offset = 7
			}
		}
		switch {
		case token == "next" || token == "this":
			continue
		case token == "today":
			offset = 0
		case token == "tomorrow":
			offset = 1
		case token == "week" && strings.Contains(s, "next week"):
			offset = 7
		case token == "tonight":
			offset, period = 0, "night"
		case token == "morning" || token == "afternoon" || token == "evening" || token == "night":
			period = token
			continue
		case token == "noon":
			token = "12:00"
		case token == "midnight":
			token, period = "0:00", "night"
		}
		if offset >= 0 {
			if haveDate {
				return time.Time{}, false, unsupported
			}
			base, haveDate = local.AddDate(0, 0, offset), true
			continue
		}
		if clock != "" {
			return time.Time{}, false, unsupported
		}
		clock = token
	}
	if clock == "" {
		clock = map[string]string{"morning": "9:00", "afternoon": "15:00", "evening": "18:00", "night": "20:00"}[period]
	}
	if clock == "" {
		if !haveDate {
			return time.Time{}, false, unsupported
		}
		return time.Date(base.Year(), base.Month(), base.Day(), 9, 0, 0, 0, loc), false, nil
	}
	hour, minute, err := parseClock(clock, period)
	if err != nil {
		return time.Time{}, false, err
	}
	result := time.Date(base.Year(), base.Month(), base.Day(), hour, minute, 0, 0, loc)
	if haveDate && period == "night" && hour < 5 || !haveDate && !result.After(local) {
		result = result.AddDate(0, 0, 1)
	}
	return result, true, nil
}

func extractDayMonth(s string) (day, month, year, rest string) {
	part := func(m []int, i int) string {
		if m[2*i] < 0 {
			return ""
		}
		return s[m[2*i]:m[2*i+1]]
	}
	before := dayMonth.FindStringSubmatchIndex(s)
	if before != nil && before[0] > 0 && strings.ContainsRune(":.", rune(s[before[0]-1])) {
		before = nil
	}
	after := monthDay.FindStringSubmatchIndex(s)
	if after != nil && after[1] < len(s) && strings.ContainsRune(":.", rune(s[after[1]])) {
		after = nil
	}
	if before != nil && after != nil {
		number, _ := strconv.Atoi(part(before, 1))
		if number > 23 || s[before[3]] != ' ' {
			after = nil
		}
	}
	if after != nil {
		return part(after, 2), part(after, 1), part(after, 3), s[:after[0]] + " " + s[after[1]:]
	}
	if before != nil {
		return part(before, 1), part(before, 2), part(before, 3), s[:before[0]] + " " + s[before[1]:]
	}
	return "", "", "", s
}

func parseClock(text, period string) (int, int, error) {
	m := timeOfDay.FindStringSubmatch(text)
	if m == nil {
		return 0, 0, fmt.Errorf("unsupported time expression %q", text)
	}
	hour, _ := strconv.Atoi(m[1])
	minute, _ := strconv.Atoi(m[2])
	if minute > 59 {
		return 0, 0, fmt.Errorf("minute must be below 60")
	}
	if m[3] == "" {
		if hour > 23 {
			return 0, 0, fmt.Errorf("hour must be below 24")
		}
		switch {
		case hour == 12 && (period == "night" || period == "morning"):
			hour = 0
		case hour > 0 && hour < 12 && (period == "afternoon" || period == "evening"), hour >= 5 && hour < 12 && period == "night":
			hour += 12
		}
		return hour, minute, nil
	}
	if hour < 1 || hour > 12 {
		return 0, 0, fmt.Errorf("invalid 12-hour time")
	}
	hour %= 12
	if m[3] == "pm" {
		hour += 12
	}
	return hour, minute, nil
}

func normalizeWhen(s string) string {
	s = fillerPrefix.ReplaceAllString(s, "")
	s = strings.NewReplacer("in the ", "", "o'clock", "", "a.m.", "am", "p.m.", "pm").Replace(s)
	s = ampmSpace.ReplaceAllString(s, "${1}${2}")
	var out []string
	for _, token := range strings.Fields(s) {
		switch token {
		case "at", "on", "@", "around", "by":
			continue
		}
		out = append(out, token)
	}
	return strings.Join(out, " ")
}

func weekday(s string) (time.Weekday, bool) {
	for i, name := range []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"} {
		if s == name || s == name[:3] {
			return time.Weekday(i), true
		}
	}
	return 0, false
}
