package main

import (
	"bufio"
	"errors"
	"os"
	"regexp"
	"strings"
)

// eventsEnv names the directory testslow writes a run's events to, for
// internal/cmd/skipsall: a file a run, named for its title.
const eventsEnv = "TESTSLOW_EVENTS"

// events is that file: a line, go test -json's own, as each test and subtest
// begins and ends, and before one that is skipped the last its t.Skip or
// t.Log wrote, which says why. A nil one keeps nothing.
type events struct {
	f    *os.File
	w    *bufio.Writer
	said map[[2]string][]byte
}

// says is a line a test's t.Skip and t.Log write: its file and line, then
// what it says.
var says = regexp.MustCompile(`^\s+\S+_test\.go:\d+: `)

// newEvents makes the file of the run titled title in dir, none where dir is
// "".
func newEvents(dir, title string) (*events, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	name := strings.Trim(regexp.MustCompile(`[^A-Za-z0-9.]+`).ReplaceAllString(title, "-"), "-")
	if name == "" {
		name = "tests"
	}
	// Two runs of one title are two files.
	f, err := os.CreateTemp(dir, name+".*.json")
	if err != nil {
		return nil, err
	}
	// CreateTemp's file is its maker's alone to read.
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		f.Close()
		return nil, err
	}
	return &events{f: f, w: bufio.NewWriter(f), said: map[[2]string][]byte{}}, nil
}

// add takes e, whose line is line.
func (v *events) add(e *event, line []byte) {
	if v == nil || e.Test == "" {
		return
	}
	k := [2]string{e.Package, e.Test}
	switch e.Action {
	case "output":
		if says.MatchString(e.Output) {
			v.said[k] = append(v.said[k][:0], line...)
		}
		return
	case "skip":
		if s := v.said[k]; s != nil {
			v.w.Write(append(s, '\n'))
		}
		delete(v.said, k)
	case "pass", "fail":
		delete(v.said, k)
	case "run":
	default:
		return
	}
	v.w.Write(line)
	v.w.WriteByte('\n')
}

func (v *events) close() error {
	if v == nil {
		return nil
	}
	return errors.Join(v.w.Flush(), v.f.Close())
}
