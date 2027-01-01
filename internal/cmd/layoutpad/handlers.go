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

var handlerLine = regexp.MustCompile(`(?m)^// .* native handlers, \d+$|^//\t\s*\d+\s+\S+$`)

// handlersSum is a sum over how long the native handlers' code is and where each
// begins, as the generated file's head says, whatever its line endings: a checkout
// on Windows may have CRLF. opcache writes the same with its count.
func handlersSum(src string) (string, error) {
	head, _, _ := strings.Cut(strings.ReplaceAll(src, "\r\n", "\n"), "\nTEXT")
	lines := handlerLine.FindAllString(head, -1)
	if len(lines) == 0 {
		return "", fmt.Errorf("%s names no handlers in its head", handlersRel)
	}
	h := fnv.New64a()
	for _, l := range lines {
		h.Write([]byte(strings.Join(strings.Fields(l), " ")))
		h.Write([]byte("\n"))
	}
	return fmt.Sprintf("%016x", h.Sum64()), nil
}

// handlersMoved is what to say where the native handlers no longer begin where
// they did when opcache last counted the op cache's sets their loops take, which
// no pad of the lock's holds, or where it found loops with a full set; "" where
// neither is so.
func handlersMoved() (string, error) {
	src, err := os.ReadFile(handlersRel)
	if err != nil {
		return "", err
	}
	sum, err := handlersSum(string(src))
	if err != nil {
		return "", err
	}
	count, err := os.ReadFile(opcacheRel)
	if err != nil {
		return "", err
	}
	return countSays(string(count), sum)
}

// countSays is handlersMoved of the count and the handlers' sum.
func countSays(count, sum string) (string, error) {
	const see = " (docs/optimizing.md, \"The order of the native handlers\")"
	_, of, ok := strings.Cut(strings.ReplaceAll(count, "\r\n", "\n"), "\nhandlers ")
	if !ok {
		return "", fmt.Errorf("%s has no line of the handlers it is of", opcacheRel)
	}
	was, of, _ := strings.Cut(of, "\n")
	if was != sum {
		return "the native handlers have moved since opcache last counted their loops' op-cache sets: count them again" + see, nil
	}
	_, of, _ = strings.Cut(of, "\n")
	if full, _, _ := strings.Cut(of, "loops with Go code "); full != "" {
		return "loops of the native handlers fill a set of the op cache and are decoded on every turn:\n" + full + "find the lines of nops that end it" + see, nil
	}
	return "", nil
}
