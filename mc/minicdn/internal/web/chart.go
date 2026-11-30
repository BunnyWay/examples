package web

import (
	"fmt"
	"html"
	"html/template"
	"strings"
	"time"

	"minicdn/internal/store"
)

// traffic is a time window of traffic: totals plus evenly spaced buckets
// (including empty ones, which the store omits).
type traffic struct {
	Window  time.Duration
	From    time.Time
	To      time.Time
	Step    time.Duration
	Totals  store.Traffic
	Buckets []store.TrafficPoint
}

// chartSteps are the bucket sizes we pick from: each divides a day, so
// buckets line up with the clock.
var chartSteps = []time.Duration{
	time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour,
}

// buckets picks the smallest step that splits window into at most 60
// buckets, and returns the start of the first bucket. Buckets are aligned to
// multiples of step since the epoch, exactly like the store groups them.
func buckets(window time.Duration, now time.Time) (time.Time, time.Duration) {
	const maxBuckets = 60
	step := chartSteps[len(chartSteps)-1]
	for _, s := range chartSteps {
		if window/s <= maxBuckets {
			step = s
			break
		}
	}
	return now.Add(-window).Truncate(step).Add(step).UTC(), step
}

// newTraffic lays points out in the buckets of the window ending at now.
func newTraffic(points []store.TrafficPoint, window time.Duration, now time.Time) traffic {
	first, step := buckets(window, now)
	t := traffic{Window: window, From: first, To: now.UTC(), Step: step}
	byTime := make(map[int64]store.TrafficPoint, len(points))
	for _, p := range points {
		byTime[p.Time.Unix()] = p
	}
	for b := first; !b.After(now); b = b.Add(step) {
		p, ok := byTime[b.Unix()]
		if !ok {
			p = store.TrafficPoint{Time: b}
		}
		t.Buckets = append(t.Buckets, p)
		t.Totals.Requests += p.Requests
		t.Totals.Hits += p.Hits
		t.Totals.Bytes += p.Bytes
		t.Totals.S2xx += p.S2xx
		t.Totals.S3xx += p.S3xx
		t.Totals.S4xx += p.S4xx
		t.Totals.S5xx += p.S5xx
	}
	return t
}

// Chart dimensions in SVG user units. The SVG scales to the container width.
const (
	chartW      = 960
	chartH      = 150
	chartLeft   = 44 // room for y-axis labels
	chartBottom = 20 // room for x-axis labels
	chartTop    = 8
)

// chart renders requests per bucket as bars, with the cache-hit share drawn
// in the accent colour at the bottom of each bar. Colours come from CSS
// classes, so the chart follows the light/dark theme.
func (t traffic) Chart() template.HTML {
	if t.Totals.Requests == 0 {
		return ""
	}
	var peak int64
	for _, b := range t.Buckets {
		peak = max(peak, b.Requests)
	}
	top := niceCeil(max(peak, 2)) // at least 2, so the half-way gridline is not 0
	plotW := float64(chartW - chartLeft)
	plotH := float64(chartH - chartTop - chartBottom)
	slot := plotW / float64(len(t.Buckets))
	barW := max(slot*0.8, 1)
	y := func(v int64) float64 { return chartTop + plotH - plotH*float64(v)/float64(top) }

	var sb strings.Builder
	fmt.Fprintf(&sb, `<svg class="chart" viewBox="0 0 %d %d" role="img" aria-label="Requests per %s, last %s">`,
		chartW, chartH, shortDuration(t.Step), shortDuration(t.Window))

	// Three gridlines: 0, half, top.
	for _, v := range []int64{0, top / 2, top} {
		fmt.Fprintf(&sb, `<line class="grid" x1="%d" x2="%d" y1="%.1f" y2="%.1f"/>`, chartLeft, chartW, y(v), y(v))
		fmt.Fprintf(&sb, `<text class="axis" x="%d" y="%.1f" text-anchor="end">%s</text>`, chartLeft-6, y(v)+4, humanCount(v))
	}

	for i, b := range t.Buckets {
		x := chartLeft + float64(i)*slot + (slot-barW)/2
		end := b.Time.Add(t.Step)
		label := fmt.Sprintf("%s–%s UTC · %s requests · %s from cache · %s",
			b.Time.UTC().Format("15:04"), end.UTC().Format("15:04"),
			exactCount(b.Requests), ratio(b.Hits, b.Requests), humanBytes(b.Bytes))
		fmt.Fprintf(&sb, `<g><title>%s</title>`, html.EscapeString(label))
		// An invisible full-height rect makes the tooltip easy to hit.
		fmt.Fprintf(&sb, `<rect class="hover" x="%.1f" y="%d" width="%.1f" height="%.1f"/>`, x, chartTop, barW, plotH)
		if b.Requests > 0 {
			fmt.Fprintf(&sb, `<rect class="miss" x="%.1f" y="%.1f" width="%.1f" height="%.1f"/>`,
				x, y(b.Requests), barW, y(0)-y(b.Requests))
			if b.Hits > 0 {
				fmt.Fprintf(&sb, `<rect class="hit" x="%.1f" y="%.1f" width="%.1f" height="%.1f"/>`,
					x, y(b.Hits), barW, y(0)-y(b.Hits))
			}
		}
		sb.WriteString(`</g>`)
	}

	// Sparse x labels: roughly six across the chart, on round times.
	every := max(len(t.Buckets)/6, 1)
	for i, b := range t.Buckets {
		if i%every != 0 {
			continue
		}
		x := chartLeft + float64(i)*slot
		fmt.Fprintf(&sb, `<text class="axis" x="%.1f" y="%d">%s</text>`, x, chartH-4, b.Time.UTC().Format("15:04"))
	}
	sb.WriteString(`</svg>`)
	return template.HTML(sb.String())
}

// niceCeil rounds v up to 1, 2 or 5 times a power of ten, so axis labels
// are round numbers.
func niceCeil(v int64) int64 {
	if v <= 1 {
		return 1
	}
	for p := int64(1); ; p *= 10 {
		for _, m := range []int64{1, 2, 5} {
			if m*p >= v {
				return m * p
			}
		}
	}
}
