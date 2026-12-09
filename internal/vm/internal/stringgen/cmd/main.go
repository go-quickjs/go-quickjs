// Command cmd writes internal/vm/stringroutines' files for amd64 and arm64.
// It is run by go generate in internal/vm.
package main

import (
	"log"

	"github.com/go-quickjs/go-quickjs/internal/vm/internal/stringgen"
)

func main() {
	files, err := stringgen.Generate()
	if err != nil {
		log.Fatal(err)
	}
	if err := stringgen.Write(files); err != nil {
		log.Fatal(err)
	}
}
