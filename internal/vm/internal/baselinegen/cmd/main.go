// Command cmd writes internal/vm/baselineroutines' files for every
// architecture (baselinegen.Generate). It is run by go generate in
// internal/vm.
package main

import (
	"log"

	"github.com/go-quickjs/go-quickjs/internal/vm/internal/baselinegen"
)

func main() {
	files, err := baselinegen.Generate()
	if err != nil {
		log.Fatal(err)
	}
	if err := baselinegen.Write(files); err != nil {
		log.Fatal(err)
	}
}
