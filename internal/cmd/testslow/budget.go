package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// The budget of a run with -budget, which keeps a package's tests from
// growing unseen. A run that passed fails yet where a test of the times' file
// took more than budgetGrown times the CPU seconds the file gives it and
// budgetSlack more, where any other took more than budgetUnnamed seconds, and
// where all of them together took more CPU than the flag's seconds: tests by
// the hundred, each short, are what makes a lane long. Each limit is in the
// file's seconds: what the run took is divided by how many of its own the
// tests the file names took for one there (speed), and a test's alone only
// where that is more than one, so that a lane whose switches make most tests
// quicker does not call one that they do not a slow one.
const (
	budgetGrown   = 3
	budgetSlack   = 15
	budgetUnnamed = 30
	// budgetListed is the seconds from which the file has a test.
	budgetListed = 4
)

// speed is how many times the seconds of times the machine takes: the
// median of the tests that have a time of 5 seconds or more and ran, by
// spent, what each took. It is 1 of a run of too few of them to say.
func speed(times []timed, spent map[string]float64) float64 {
	var ratios []float64
	for _, t := range times {
		if s, ok := spent[t.name]; ok && t.seconds >= 5 {
			ratios = append(ratios, s/t.seconds)
		}
	}
	if len(ratios) < 10 {
		return 1
	}
	slices.Sort(ratios)
	return ratios[len(ratios)/2]
}

// overBudget is an error naming what is over the budget, with what it took,
// and nil where nothing is. spent is the CPU seconds of the tests that had a
// process of their own, results has every test's seconds (whole) -- but of those in
// beside (-together's), which are what it and its neighbours took, only all
// together are counted -- and total is the CPU seconds of all, which may be
// limit; path is the times' file. Where all together are over, it names the
// tests furthest over their seconds in the file, or over budgetListed for one
// that is not in it.
func overBudget(times []timed, spent map[string]float64, beside map[string]bool, results []result, total, limit float64, path string) error {
	machine := speed(times, spent)
	by := max(1, machine)
	of := map[string]float64{}
	for _, t := range times {
		of[t.name] = t.seconds
	}
	var over []string
	type growth struct {
		name string
		by   float64
	}
	var grown []growth
	for _, r := range results {
		took, ok := spent[r.test]
		if !ok {
			if beside[r.test] {
				continue
			}
			took = r.whole
		}
		seconds, named := of[r.test]
		if g := took/machine - max(seconds, budgetListed); g >= 1 {
			grown = append(grown, growth{r.test, g})
		}
		took /= by
		switch {
		case named && took > float64(budgetGrown*seconds)+budgetSlack:
			over = append(over, fmt.Sprintf("%s took %.0f s, and %s has it at %g", r.test, took, path, seconds))
		case !named && took > budgetUnnamed:
			over = append(over, fmt.Sprintf("%s took %.0f s, and is not in %s", r.test, took, path))
		}
	}
	if total /= machine; total > limit {
		over = append(over, fmt.Sprintf("the %d tests took %.0f s of CPU, and -budget gives them %.0f", len(results), total, limit))
		slices.SortStableFunc(grown, func(a, b growth) int { return cmp.Compare(b.by, a.by) })
		var most []string
		for _, g := range grown[:min(len(grown), 5)] {
			most = append(most, fmt.Sprintf("%s by %.0f", g.name, g.by))
		}
		if len(most) != 0 {
			over = append(over, fmt.Sprintf("most over their seconds in %s: %s", path, strings.Join(most, ", ")))
		}
	}
	if len(over) == 0 {
		return nil
	}
	slow := ""
	if machine != 1 {
		slow = fmt.Sprintf(" (in the seconds of the times' file, for one of which this run takes %.1f)", machine)
	}
	return fmt.Errorf("the tests pass and are over their time%s:\n\t%s\nHave them find what they find in less. Where the time is worth it, give the test's line in %s its new seconds, a new test one (\"TestName SECONDS\"), or raise the -budget, and say why in the commit",
		slow, strings.Join(over, "\n\t"), path)
}
