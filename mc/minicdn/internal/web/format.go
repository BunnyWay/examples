package web

import (
	"fmt"
	"html/template"
	"slices"
	"strconv"
	"strings"
	"time"

	"minicdn/internal/store"
)

// Formatting helpers used by templates. Every humanised value is shown with
// its exact form in a title attribute, so nothing is lost by rounding.

// humanCount formats n as 950, 12.4k, 3.2M.
func humanCount(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1_000_000:
		return trimZero(float64(n)/1e3) + "k"
	case n < 1_000_000_000:
		return trimZero(float64(n)/1e6) + "M"
	default:
		return trimZero(float64(n)/1e9) + "G"
	}
}

// humanBytes formats n in decimal units: 512 B, 3.2 GB.
func humanBytes(n int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB", "PB"}
	v := float64(n)
	i := 0
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return trimZero(v) + " " + units[i]
}

// trimZero formats v with one decimal below 100 and none above, dropping a
// trailing ".0".
func trimZero(v float64) string {
	if v >= 100 {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0")
}

// exactCount formats n with thousands separators: 1,234,567.
func exactCount(n int64) string {
	s := strconv.FormatInt(n, 10)
	if n < 0 {
		return "-" + exactCount(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// ratio formats part/total as a percentage, or an en dash when total is 0.
func ratio(part, total int64) string {
	if total == 0 {
		return "–"
	}
	return strconv.FormatFloat(float64(part)*100/float64(total), 'f', 1, 64) + "%"
}

// ago formats how long before now t was: "12s ago", "5m ago".
func ago(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := now.Sub(t)
	if d < 0 {
		return "just now"
	}
	return shortDuration(d) + " ago"
}

// in formats how long after now t is: "in 14m".
func in(now, t time.Time) string {
	d := t.Sub(now)
	if d <= 0 {
		return "now"
	}
	return "in " + shortDuration(d)
}

func shortDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// absTime is the exact form of a time, for title attributes.
func absTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}

func date(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

var ttlUnits = []struct {
	suffix  string
	seconds int
}{
	{"d", 86400},
	{"h", 3600},
	{"m", 60},
	{"s", 1},
}

// formatTTL shows seconds in the largest unit that divides it exactly, so
// that what the user typed ("7d") is what they see again.
func formatTTL(seconds int) string {
	if seconds == 0 {
		return "0"
	}
	for _, u := range ttlUnits {
		if seconds%u.seconds == 0 {
			return strconv.Itoa(seconds/u.seconds) + u.suffix
		}
	}
	return strconv.Itoa(seconds)
}

// parseTTL accepts plain seconds ("3600") or a number with one unit of s, m,
// h or d ("90s", "15m", "1h", "7d").
func parseTTL(s string) (int, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0, fmt.Errorf("is required")
	}
	mult := 1
	for _, u := range ttlUnits {
		if strings.HasSuffix(s, u.suffix) {
			s = strings.TrimSuffix(s, u.suffix)
			mult = u.seconds
			break
		}
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("must be a number of seconds, or a number followed by s, m, h or d (e.g. 1h, 7d)")
	}
	if n > 1<<31/mult {
		return 0, fmt.Errorf("is too large")
	}
	return n * mult, nil
}

// checkbox is the data of the "checkbox" template.
type checkbox struct {
	Name, Label, Help string
	Checked           bool
}

// headerRows pads the custom header list with blank rows, so the form works
// without JavaScript (the script only adds more rows).
func headerRows(headers []store.Header) []store.Header {
	rows := slices.Clone(headers)
	for len(rows) < len(headers)+1 || len(rows) < 3 {
		rows = append(rows, store.Header{})
	}
	return rows
}

var funcs = template.FuncMap{
	"humanCount":  humanCount,
	"humanBytes":  humanBytes,
	"exactCount":  exactCount,
	"ratio":       ratio,
	"ago":         func(t time.Time) string { return ago(time.Now(), t) },
	"in":          func(t time.Time) string { return in(time.Now(), t) },
	"absTime":     absTime,
	"date":        date,
	"ttl":         formatTTL,
	"dur":         shortDuration,
	"headerRows":  headerRows,
	"commaBreaks": commaBreaks,
	"check": func(name, label string, checked bool, help string) checkbox {
		return checkbox{Name: name, Label: label, Help: help, Checked: checked}
	},
	"rest": func(list []string) int { return len(list) - 1 },
}

// commaBreaks escapes a comma-separated list and marks a line-break
// opportunity after each comma, so a long list (the platform's public
// endpoints) wraps between entries instead of inside an address or port.
func commaBreaks(s string) template.HTML {
	parts := strings.Split(s, ",")
	for i, p := range parts {
		parts[i] = template.HTMLEscapeString(p)
	}
	return template.HTML(strings.Join(parts, ",<wbr>"))
}
