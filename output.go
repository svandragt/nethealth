package main

import (
	"fmt"
	"time"
)

// grade is the three-state health of a single measurement.
type grade int

const (
	ok grade = iota
	warnG
	badG
)

var colorOn = true

func disableColor() { colorOn = false }

func paint(code, s string) string {
	if !colorOn {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func bold(s string) string  { return paint("1", s) }
func dim(s string) string   { return paint("2", s) }
func cyan(s string) string  { return paint("36", s) }
func green(s string) string { return paint("32", s) }
func amber(s string) string { return paint("33", s) }
func red(s string) string   { return paint("31", s) }

func good(s string) string { return green(s) }
func bad(s string) string  { return red(s) }
func warn(s string) string { return amber(s) }

func (g grade) tag() string {
	switch g {
	case ok:
		return green("OK  ")
	case warnG:
		return amber("WARN")
	default:
		return red("BAD ")
	}
}

// gradeDur grades a duration where lower is better.
func gradeDur(v, warnAt, badAt time.Duration) grade {
	switch {
	case v >= badAt:
		return badG
	case v >= warnAt:
		return warnG
	default:
		return ok
	}
}

// gradeFloat grades a value where lower is better (e.g. loss %).
func gradeFloat(v, warnAt, badAt float64) grade {
	switch {
	case v >= badAt:
		return badG
	case v >= warnAt:
		return warnG
	default:
		return ok
	}
}

// gradeFloatHigher grades a value where higher is better (e.g. Mbps).
func gradeFloatHigher(v, goodAt, warnAt float64) grade {
	switch {
	case v >= goodAt:
		return ok
	case v >= warnAt:
		return warnG
	default:
		return badG
	}
}

func line(g grade, label, value string) {
	fmt.Printf("  %s %-18s %s\n", g.tag(), label, value)
}
