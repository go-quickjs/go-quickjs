package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// TestTypesInACycleAreSeen asks of types that have one another in them whether they have
// a reference, each of them first: what was found of one while another was being asked
// must not stay when it was found too early.
func TestTypesInACycleAreSeen(t *testing.T) {
	t.Parallel()
	const src = `package p
type Value uint64
type owner struct { parts []*part; more map[string]*other; vals []Value }
type part struct { of *owner; next *part }
type other struct { p *part; n int }
type plain struct { of *plainOwner }
type plainOwner struct { parts []*plain; n int }`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{}).Check("p", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"owner", "part", "other", "plain", "plainOwner"}
	for first := range names {
		refs := set("Value")
		g := &graph{pkgInfo: &pkgInfo{pkg: pkg, pkgs: map[*types.Package]bool{pkg: true}}}
		c := &checker{graph: g, rules: rules{refs: refs}, memo: map[types.Type][2]bool{}}
		b := &barrierChecker{graph: g, memo: map[types.Type]bool{}}
		b.refs = refs
		for i := range names {
			name := names[(first+i)%len(names)]
			typ, want := pkg.Scope().Lookup(name).Type(), name[:2] != "pl"
			if own, far := c.kept(typ); own || far != want {
				t.Errorf("%s first: kept says %v, %v of %s", names[first], own, far, name)
			}
			if got := b.holds(typ); got != want {
				t.Errorf("%s first: holds says %v of %s", names[first], got, name)
			}
		}
	}
}
