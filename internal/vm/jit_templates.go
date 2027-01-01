//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// templateObjects are the objects cl's tagged templates' sites hand their
// tags, in the order of its function's Templates, for code that holds each
// as a constant (ir.TemplateObject). Those not run yet are made here, of
// cl's realm: when a site's object is made is nothing a script can tell.
// The slice is not written again, so a compile in the background may read
// it. It is nil for a function of no tagged template: a snapshot's node keeps
// the one word (TestJITSnapshotNodeSize).
func (r *Runtime) templateObjects(cl *closure) *[]Object {
	n := len(cl.fn.Templates)
	if n == 0 || cl.realm == nil {
		return nil
	}
	prev := r.pushRealm(cl.realm)
	defer r.popRealm(prev)
	objects := make([]Object, n)
	for i := range objects {
		objects[i] = r.templateObject(cl.fn, i)
	}
	return &objects
}
