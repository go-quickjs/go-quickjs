// Command cmd writes internal/vm/regexproutines' files for amd64 and arm64.
// It is run by go generate in internal/vm.
package main

import (
	"log"

	"github.com/go-quickjs/go-quickjs/internal/vm/internal/regexpgen"
)

func main() {
	files, err := regexpgen.Generate()
	if err != nil {
		log.Fatal(err)
	}
	if err := regexpgen.Write(files); err != nil {
		log.Fatal(err)
	}
}
