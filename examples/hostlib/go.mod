module example.com/hostlib

go 1.25.0

// The engine is the one of the checkout this example is in. A library of your
// own requires a release of it instead. Its path is not under go-quickjs's on
// purpose: go would let one that is import the engine's internal packages.
replace github.com/go-quickjs/go-quickjs => ../..

require github.com/go-quickjs/go-quickjs v0.0.0-00010101000000-000000000000

require (
	github.com/go-quickjs/go-intl v0.11.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	golang.org/x/sys v0.41.0 // indirect
)
