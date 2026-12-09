//go:build quickjs_nativelayout

// Command layout prints vm.StringLayout() as JSON for stringgen.
package main

import (
	"encoding/json"
	"log"
	"os"

	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/stringgen"
)

func main() {
	offs, sizes, consts := vm.StringLayout()
	if err := json.NewEncoder(os.Stdout).Encode(stringgen.Layout{
		Offsets: offs,
		Sizes:   sizes,
		Consts:  consts,
	}); err != nil {
		log.Fatal(err)
	}
}
