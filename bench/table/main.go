// Command table reads Go benchmark lines from every runtime's harness
// (bench/run.sh) and prints one Markdown table: a row per scenario, a column
// per runtime, each cell the median ns/op of the runs and allocs/op.
package main

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Rows and columns, in SCENARIOS.md's order.
var (
	scenarios = []string{
		"add", "greet", "transform", "host-call", "host-call (per call)", "sum-list",
		"echo-bytes", "echo", "bump", "acc-push", "acc-lifecycle", "http-echo", "command",
	}
	runtimes = []string{"Watigo", "Native", "NativeWatigoConfig"}
)

// BenchmarkWatigo/add-14  4754482  50.89 ns/op  0 B/op  0 allocs/op
var line = regexp.MustCompile(`^Benchmark(\w+)/(\S+?)(?:-\d+)?\s+\d+\s+(.*)$`)

type cell struct {
	ns     []float64
	allocs []float64
}

func main() {
	cells := map[[2]string]*cell{}
	add := func(rt, sc string, ns, allocs float64) {
		k := [2]string{rt, sc}
		if cells[k] == nil {
			cells[k] = &cell{}
		}
		cells[k].ns = append(cells[k].ns, ns)
		if allocs >= 0 {
			cells[k].allocs = append(cells[k].allocs, allocs)
		}
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		m := line.FindStringSubmatch(strings.TrimSpace(in.Text()))
		if m == nil {
			continue
		}
		rt, sc, metrics := m[1], m[2], metrics(m[3])
		ns, ok := metrics["ns/op"]
		if !ok {
			continue
		}
		allocs, ok := metrics["allocs/op"]
		if !ok {
			allocs = -1
		}
		add(rt, sc, ns, allocs)
		if per, ok := metrics["ns/hostcall"]; ok {
			add(rt, sc+" (per call)", per, -1)
		}
	}
	if err := in.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Print("| Scenario |")
	for _, rt := range runtimes {
		fmt.Printf(" %s |", rt)
	}
	fmt.Print("\n|---|")
	for range runtimes {
		fmt.Print("---:|")
	}
	fmt.Println()
	for _, sc := range scenarios {
		fmt.Printf("| `%s` |", sc)
		for _, rt := range runtimes {
			c := cells[[2]string{rt, sc}]
			if c == nil {
				fmt.Print(" — |")
				continue
			}
			s := duration(median(c.ns))
			if len(c.allocs) > 0 {
				s += fmt.Sprintf(" (%s)", trim(median(c.allocs)))
			}
			fmt.Printf(" %s |", s)
		}
		fmt.Println()
	}
	fmt.Println("\nMedian time per operation, with heap allocations per operation in parentheses. — : not run.")
}

// metrics parses "50.89 ns/op  0 B/op  0 allocs/op" into unit → value.
func metrics(s string) map[string]float64 {
	f := strings.Fields(s)
	m := map[string]float64{}
	for i := 0; i+1 < len(f); i += 2 {
		if v, err := strconv.ParseFloat(f[i], 64); err == nil {
			m[f[i+1]] = v
		}
	}
	return m
}

func median(xs []float64) float64 {
	xs = slices.Clone(xs)
	slices.Sort(xs)
	n := len(xs)
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}

func duration(ns float64) string {
	switch {
	case ns >= 1e6:
		return fmt.Sprintf("%.2f ms", ns/1e6)
	case ns >= 1e3:
		return fmt.Sprintf("%.2f µs", ns/1e3)
	case ns >= 100:
		return fmt.Sprintf("%.0f ns", ns)
	default:
		return fmt.Sprintf("%.1f ns", ns)
	}
}

func trim(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
