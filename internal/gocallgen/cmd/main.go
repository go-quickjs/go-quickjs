// Command cmd writes the calls of Go functions that need no reflection and the guide's
// list of them. It is run by go generate in the repository's root.
package main

import (
	"log"

	"github.com/go-quickjs/go-quickjs/internal/gocallgen"
)

func main() {
	if err := gocallgen.Write(); err != nil {
		log.Fatal(err)
	}
}
