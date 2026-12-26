package main

import (
	"os"
	"strings"
)

// cpuModel is the name of the machine's CPU as /proc/cpuinfo has it, "" where
// it has none: a hosted runner is one of several models, whose times differ
// by half, so that a run's seconds say little without it.
func cpuModel() string {
	info, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	return modelIn(string(info))
}

// modelIn is the first CPU's name in the text of a /proc/cpuinfo: its model
// name or, as arm64's kernel gives none, its implementer and part.
func modelIn(info string) string {
	of := map[string]string{}
	for line := range strings.Lines(info) {
		key, value, ok := strings.Cut(line, ":")
		if key = strings.TrimSpace(key); ok && of[key] == "" {
			of[key] = strings.TrimSpace(value)
		}
	}
	if name := of["model name"]; name != "" {
		return name
	}
	if part := of["CPU part"]; part != "" {
		return "implementer " + of["CPU implementer"] + " part " + part
	}
	return ""
}
