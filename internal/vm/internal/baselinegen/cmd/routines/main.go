//go:build quickjs_nativelayout

// Command routines prints the baseline tier's routines as package vm's
// build with its tags lays them (vm.BaselineRoutines, which only the
// quickjs_nativelayout tag builds), as JSON (baselinegen.Routines):
// baselinegen.Read runs it on the host.
package main

import (
	"encoding/json"
	"log"
	"os"

	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/baselinegen"
)

func main() {
	code, off, sum := vm.BaselineRoutines()
	if err := json.NewEncoder(os.Stdout).Encode(baselinegen.Routines{GOARCH: baseline.Arch, Code: code, Off: off, Sum: sum}); err != nil {
		log.Fatal(err)
	}
}
