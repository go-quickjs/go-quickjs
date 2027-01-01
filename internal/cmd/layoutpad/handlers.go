package main

import (
	"fmt"
	"hash/fnv"
	"os"
	"regexp"
	"strings"
)

const (
	handlersRel = "internal/vm/native_handlers_amd64.s"
	opcacheRel  = "internal/vm/opcache.txt"
)

var handlerLine = regexp.MustCompile(`(?m)^//\t\s*\d+\s+\S+$`)

// handlersSum is a sum over where each native handler begins, as the generated
// file's head lists them: opcache writes the same with its count.
func handlersSum(src string) string {
	head, _, _ := strings.Cut(src, "\nTEXT")
	h := fnv.New64a()
	for _, l := range handlerLine.FindAllString(head, -1) {
		h.Write([]byte(strings.Join(strings.Fields(l), " ")))
		h.Write([]byte("\n"))
	}
	return fmt.Sprintf("%016x", h.Sum64())
}

// handlersMoved is what to say where the native handlers no longer begin where
// they did when opcache last counted the op cache's sets their loops take, which
// no pad of the lock's holds; "" where they do.
func handlersMoved() (string, error) {
	src, err := os.ReadFile(handlersRel)
	if err != nil {
		return "", err
	}
	count, err := os.ReadFile(opcacheRel)
	if err != nil {
		return "", err
	}
	for l := range strings.Lines(string(count)) {
		if sum, ok := strings.CutPrefix(l, "handlers "); ok {
			if strings.TrimSpace(sum) == handlersSum(string(src)) {
				return "", nil
			}
			return "the native handlers have moved since opcache last counted their loops' op-cache sets: count them again before a release (docs/optimizing.md, \"The order of the native handlers\")", nil
		}
	}
	return "", fmt.Errorf("%s has no line of the handlers it is of", opcacheRel)
}
