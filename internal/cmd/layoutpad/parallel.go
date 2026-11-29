package main

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"runtime"
	"sync"
	"time"
)

// The configurations are solved at once, each by a solver of its own: a
// configuration's builds read only its own files (each constrained to its
// GOOS, GOARCH and tags), so that one configuration's writes never change
// another's build, and its solve is the one it has alone. What all of them
// share -- the position files, the targets file and the equality lists --
// is written once, before the solves or after all of them, in the
// configuration order the targets file has.

// A solver is one configuration's solve: its levers' history and its
// output, which is printed in configuration order whatever order the
// solves end in.
type solver struct {
	c       *config
	out     io.Writer
	verbose bool
	// leverBefore is each code lever's value before its last change, in
	// the solve under way.
	leverBefore map[string]int
	// dataTried is the values each data lever has had in this run.
	dataTried map[string]map[int]bool
}

func newSolver(c *config, out io.Writer, verbose bool) *solver {
	return &solver{c: c, out: out, verbose: verbose, leverBefore: map[string]int{}, dataTried: map[string]map[int]bool{}}
}

// buildBytes is what one build of v8bench is taken to need of memory when
// -j is not given: -j is the configurations' count but no more builds than
// the free memory holds. Eight at once peaked at 8.9 GB of commit, the
// largest process (package vm's compile) at 1.5 GB.
const buildBytes = 2 << 30

// memoryReserve is the memory -j's default leaves free besides the builds.
const memoryReserve = 4 << 30

// defaultJobs is how many configurations are solved at once without -j:
// every one of n, within the memory free now.
func defaultJobs(n int) int {
	if free := freeMemory(); free > 0 {
		fit := int((free - memoryReserve) / buildBytes)
		n = min(n, max(fit, 1))
	}
	return max(1, min(n, runtime.NumCPU()))
}

// task is one configuration's run in forEachConfig.
type task struct {
	c    *config
	out  bytes.Buffer
	err  error
	done chan struct{}
}

// forEachConfig runs f for every configuration of cs, jobs at a time, and
// writes each one's output to w in cs's order once it and those before it are
// done. A configuration that fails stops what has not started; its output
// and those before it are printed, and its error returned.
func forEachConfig(w io.Writer, cs []*config, jobs int, f func(c *config, out io.Writer) error) error {
	tasks := make([]*task, len(cs))
	for i, c := range cs {
		tasks[i] = &task{c: c, done: make(chan struct{})}
	}
	var (
		mu      sync.Mutex
		next    int
		stopped bool
		wg      sync.WaitGroup
	)
	jobs = max(1, min(jobs, len(cs)))
	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if stopped || next == len(tasks) {
					mu.Unlock()
					return
				}
				t := tasks[next]
				next++
				mu.Unlock()
				t.err = f(t.c, &t.out)
				if t.err != nil {
					mu.Lock()
					stopped = true
					mu.Unlock()
				}
				close(t.done)
			}
		}()
	}
	// Configurations are taken in order, so every one before a failed one
	// was taken and ends.
	for _, t := range tasks {
		<-t.done
		w.Write(t.out.Bytes())
		if t.err != nil {
			wg.Wait()
			return t.err
		}
	}
	wg.Wait()
	return nil
}

// replaceFile writes b to path through a file beside it and a rename, so
// that a build of another configuration, listing the package's files at
// the same moment, reads the file whole, before or after. Windows refuses
// the rename while another process has the file open; it is tried again.
func replaceFile(path string, b []byte) error {
	tmp := fmt.Sprintf("%s.%d-%d.layoutpad-tmp", path, os.Getpid(), rand.Uint64())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	var err error
	for wait := time.Millisecond; ; wait *= 2 {
		if err = os.Rename(tmp, path); err == nil {
			return nil
		}
		if wait > 4*time.Second {
			break
		}
		time.Sleep(wait)
	}
	os.Remove(tmp)
	return err
}
