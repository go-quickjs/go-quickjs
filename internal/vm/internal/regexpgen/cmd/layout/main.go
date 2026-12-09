//go:build quickjs_nativelayout

// Command layout prints vm.RegExpLayout() as JSON for regexpgen.
package main

import (
	"encoding/json"
	"log"
	"os"

	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/regexpgen"
)

func main() {
	offs, sizes, consts := vm.RegExpLayout()
	if err := json.NewEncoder(os.Stdout).Encode(regexpgen.Layout{
		Offsets: offs,
		Sizes:   sizes,
		Consts:  consts,
	}); err != nil {
		log.Fatal(err)
	}
}
