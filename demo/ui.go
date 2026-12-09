package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// ui prints the narration. Colors only on a terminal (and never with
// NO_COLOR); the text is the same either way, so a recording or a log reads
// the same.
type ui struct {
	color  bool
	pace   time.Duration
	start  time.Time
	passes int
}

func newUI(pace time.Duration) *ui {
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	if fi, err := os.Stdout.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		color = false
	}
	return &ui{color: color, pace: pace, start: time.Now()}
}

func (u *ui) paint(code, s string) string {
	if !u.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// banner opens the demo.
func (u *ui) banner(lines ...string) {
	rule := strings.Repeat("=", 78)
	fmt.Println(u.paint("1", rule))
	for _, l := range lines {
		fmt.Println(u.paint("1", "  "+l))
	}
	fmt.Println(u.paint("1", rule))
}

// section starts a scenario: a title and what it shows.
func (u *ui) section(n, of int, title string, what ...string) {
	fmt.Println()
	fmt.Println(u.paint("1;36", fmt.Sprintf("[%d/%d] %s", n, of, title)))
	for _, w := range what {
		fmt.Println(u.paint("2", "      "+w))
	}
	u.pause()
}

// step narrates an action.
func (u *ui) step(format string, args ...any) {
	fmt.Printf("  %s %s\n", u.paint("34", "->"), fmt.Sprintf(format, args...))
}

// info prints a detail under a step.
func (u *ui) info(format string, args ...any) {
	fmt.Printf("     %s\n", u.paint("2", fmt.Sprintf(format, args...)))
}

// pass records and prints a checked invariant.
func (u *ui) pass(format string, args ...any) {
	u.passes++
	fmt.Printf("  %s %s\n", u.paint("1;32", "PASS"), fmt.Sprintf(format, args...))
	u.pause()
}

// fail prints the failed check and exits.
func (u *ui) fail(format string, args ...any) {
	fmt.Printf("  %s %s\n", u.paint("1;31", "FAIL"), fmt.Sprintf(format, args...))
	panic(errFailed)
}

func (u *ui) pause() {
	if u.pace > 0 {
		time.Sleep(u.pace)
	}
}

func (u *ui) elapsed() time.Duration { return time.Since(u.start).Round(time.Second) }

// usdc formats atomic units of a 6-decimal token.
func usdc(units int64) string {
	sign := ""
	if units < 0 {
		sign, units = "-", -units
	}
	return fmt.Sprintf("%s%d.%06d USDC", sign, units/1_000_000, units%1_000_000)
}
